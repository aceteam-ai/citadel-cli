//go:build windows

package worklock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// TestWorkerLockRecordReadableWhileHeld is the #1875 acceptance: while Acquire
// holds the worker lock on byte 0, a second handle still reads the holder PID.
// It also checks the two values runWork's duplicate path reads: Acquire's
// ErrAlreadyRunning must name the holder and IsHeld must report it live, so a
// duplicate worker takes the benign exit-0 no-op rather than the strict refusal
// naming PID 0.
func TestWorkerLockRecordReadableWhileHeld(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "network")
	l, err := Acquire(stateDir, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	if held, pid := IsHeld(stateDir); !held || pid != os.Getpid() {
		t.Fatalf("IsHeld = (%v, %d), want (true, %d)", held, pid, os.Getpid())
	}
	if rec, ok := ReadHolder(stateDir); !ok || rec.PID != os.Getpid() || rec.Version != "test" {
		t.Fatalf("ReadHolder = (%+v, %v), want PID %d version test", rec, ok, os.Getpid())
	}

	_, err = Acquire(stateDir, "test", nil)
	var running *ErrAlreadyRunning
	if !errors.As(err, &running) || running.PID != os.Getpid() {
		t.Fatalf("second Acquire err = %v, want ErrAlreadyRunning naming PID %d", err, os.Getpid())
	}

	l.Release()
	if held, _ := IsHeld(stateDir); held {
		t.Fatal("IsHeld reports held after Release")
	}
}

// TestWorkerLockOlderHolderStillNamed simulates a holder from a build that
// wrote its record at offset 0 and locks byte 0: the record's first byte is
// unreadable, and the PID is still recovered from the rest.
func TestWorkerLockOlderHolderStillNamed(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "network")
	path := LockPathForStateDir(stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(encodeRecord(lockRecord{PID: os.Getpid(), StartUnix: 1700000000}), 0); err != nil {
		t.Fatal(err)
	}
	ov := windows.Overlapped{}
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ov); err != nil {
		t.Fatal(err)
	}
	defer func() {
		unlock := windows.Overlapped{}
		_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &unlock)
	}()

	if held, pid := IsHeld(stateDir); !held || pid != os.Getpid() {
		t.Fatalf("IsHeld = (%v, %d), want (true, %d)", held, pid, os.Getpid())
	}
	_, err = Acquire(stateDir, "test", nil)
	var running *ErrAlreadyRunning
	if !errors.As(err, &running) || running.PID != os.Getpid() {
		t.Fatalf("Acquire err = %v, want ErrAlreadyRunning naming PID %d", err, os.Getpid())
	}
}
