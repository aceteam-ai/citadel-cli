//go:build windows

package worklock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// Lock is a held single-instance worker lock (Windows).
type Lock struct {
	f    *os.File
	path string
	// offset is the locked byte (see recordFreeLockOffset).
	offset uint32
}

// recordFreeLockOffset is the byte AcquireFile and IsHeldFile lock. Windows
// byte-range locks are mandatory: while one handle holds byte 0, every other
// handle, even in the same process, is refused a read of it, so a probe that
// locks the record's own byte can never read the holder PID. Locking a byte far
// past the record keeps the record readable. The worker lock (Acquire, IsHeld)
// stays on byte 0 so old and new binaries still exclude each other; never use
// AcquireFile for citadel-work.lock. Its record is kept readable instead by
// writing it from offset 1 behind recordPad (#1875).
const recordFreeLockOffset = 1 << 30

// Acquire takes an exclusive, non-blocking lock on the worker lock file derived
// from stateDir using LockFileEx with LOCKFILE_FAIL_IMMEDIATELY. Windows advisory
// locks are released by the OS when the owning handle is closed or the process
// exits, so a crashed worker never leaves a blocking lock.
func Acquire(stateDir, version string, logf func(format string, args ...any)) (*Lock, error) {
	return acquireAt(LockPathForStateDir(stateDir), version, logf, 0)
}

// AcquireFile is Acquire for an explicit lock file path, for a single-instance
// guard other than the worker lock (the per-user supervisor's lock). Same
// semantics: exclusive, non-blocking, released by the OS on process death.
//
// On Windows it locks recordFreeLockOffset, not byte 0, so IsHeldFile can read
// the holder's record.
func AcquireFile(path, version string, logf func(format string, args ...any)) (*Lock, error) {
	return acquireAt(path, version, logf, recordFreeLockOffset)
}

func acquireAt(path, version string, logf func(format string, args ...any), offset uint32) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("worklock: create lock dir: %w", err)
	}

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("worklock: open lock file %s: %w", path, err)
	}

	handle := windows.Handle(f.Fd())
	overlapped := windows.Overlapped{Offset: offset}
	// Lock one byte exclusively, failing immediately if held.
	lockErr := windows.LockFileEx(
		handle,
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &overlapped,
	)
	if lockErr != nil {
		rec := readRecord(f)
		_ = f.Close()
		// ERROR_LOCK_VIOLATION (33) is the "already held" signal.
		if lockErr == windows.ERROR_LOCK_VIOLATION {
			return nil, &ErrAlreadyRunning{PID: rec.PID, StartTime: startTime(rec), Path: path}
		}
		return nil, fmt.Errorf("worklock: LockFileEx %s: %w", path, lockErr)
	}

	if prev := readRecord(f); prev.PID > 0 && prev.PID != os.Getpid() {
		if decideStaleLock(prev.PID, os.Getpid(), processAlive(prev.PID), processIsCitadel(prev.PID)) == actionReclaim && logf != nil {
			logf("worklock: reclaimed stale worker lock from PID %d (%s)", prev.PID, path)
		}
	}

	if err := f.Truncate(0); err == nil {
		rec := lockRecord{PID: os.Getpid(), StartUnix: time.Now().Unix(), Version: version}
		data := encodeRecord(rec)
		if offset == 0 {
			// This handle locks byte 0, so keep the record off it (#1875).
			data = encodePaddedRecord(rec)
		}
		_, _ = f.WriteAt(data, 0)
		_ = f.Sync()
	}

	return &Lock{f: f, path: path, offset: offset}, nil
}

// IsHeld reports whether a live citadel worker currently holds the single-instance
// lock for the node keyed to stateDir, WITHOUT acquiring, reclaiming, or otherwise
// disturbing it. It is the read-only counterpart to Acquire, not ownership
// authority (see the Unix build for the full contract): a non-blocking exclusive LockFileEx probe on a separate handle
// detects contention, the probe is unlocked immediately, and only a live citadel
// holder PID is reported as held. A missing or stale lock reports not held.
func IsHeld(stateDir string) (held bool, holderPID int) {
	return isHeldAt(LockPathForStateDir(stateDir), 0, true)
}

// IsHeldFile is IsHeld for a lock taken with AcquireFile.
func IsHeldFile(path string) (held bool, holderPID int) {
	return isHeldAt(path, recordFreeLockOffset, true)
}

// IsHeldFileByPID checks the OS lock and its recorded live PID without
// requiring the executable name to match the worker name.
func IsHeldFileByPID(path string) (held bool, holderPID int) {
	return isHeldAt(path, recordFreeLockOffset, false)
}

func isHeldAt(path string, offset uint32, requireWorkerName bool) (held bool, holderPID int) {
	f, err := os.OpenFile(path, os.O_RDONLY, 0o600)
	if err != nil {
		return false, 0
	}
	defer func() { _ = f.Close() }()

	rec := readRecord(f)

	handle := windows.Handle(f.Fd())
	overlapped := windows.Overlapped{Offset: offset}
	lockErr := windows.LockFileEx(
		handle,
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &overlapped,
	)
	if lockErr == nil {
		// Acquired the probe lock: no one else holds it. Release immediately.
		unlockOverlapped := windows.Overlapped{Offset: offset}
		_ = windows.UnlockFileEx(handle, 0, 1, 0, &unlockOverlapped)
		return false, 0
	}
	if lockErr != windows.ERROR_LOCK_VIOLATION {
		// Unexpected error: fail open (report not held).
		return false, 0
	}

	if rec.PID > 0 && processAlive(rec.PID) && (!requireWorkerName || processIsCitadel(rec.PID)) {
		return true, rec.PID
	}
	return false, 0
}

// startTime converts a record's start timestamp to a time.Time, or the zero value
// when unknown (e.g. a legacy bare-PID lock file with no timestamp).
func startTime(rec lockRecord) time.Time {
	if rec.StartUnix <= 0 {
		return time.Time{}
	}
	return time.Unix(rec.StartUnix, 0)
}

// Release relinquishes the lock and removes the lock file.
func (l *Lock) Release() {
	if l == nil || l.f == nil {
		return
	}
	handle := windows.Handle(l.f.Fd())
	overlapped := windows.Overlapped{Offset: l.offset}
	_ = windows.UnlockFileEx(handle, 0, 1, 0, &overlapped)
	_ = l.f.Close()
	_ = os.Remove(l.path)
	l.f = nil
}

// Path returns the lock file path (for diagnostics).
func (l *Lock) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

// readRecord reads the holder record. When another handle holds the worker lock
// on byte 0, a read covering that byte fails with ERROR_LOCK_VIOLATION, so the
// record is read again from offset 1 (see recordPad and decodeRecordAfterPad).
func readRecord(f *os.File) lockRecord {
	buf := make([]byte, 512)
	n, err := f.ReadAt(buf, 0)
	if n > 0 {
		return decodeRecord(buf[:n])
	}
	if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return lockRecord{}
	}
	n, _ = f.ReadAt(buf, 1)
	if n <= 0 {
		return lockRecord{}
	}
	return decodeRecordAfterPad(buf[:n])
}

// processIsCitadel reports whether the given PID is a citadel process. On Windows
// there is no cheap /proc/<pid>/cmdline equivalent, so this is a best-effort no-op
// that returns true (fail closed): an alive holder is still refused, and the
// LockFileEx advisory lock remains the authoritative singleton guard.
func processIsCitadel(pid int) bool {
	return pid > 0
}

// processAlive reports whether a process with the given PID is alive on Windows.
// OpenProcess with QUERY_LIMITED_INFORMATION succeeds for a live process; failure
// (e.g. ERROR_INVALID_PARAMETER for a gone PID) means not alive.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		// Handle opened but state unknown; treat as alive to be safe (refuse).
		return true
	}
	const stillActive = 259 // STILL_ACTIVE
	return code == stillActive
}
