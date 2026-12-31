package platform

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// managedXvfbFiles records the inode and PID of each display this process
// started. Cleanup never searches for or removes a display owned by another
// process, even when its display number is later reused.
type managedXvfbFiles struct {
	lockPath, socketPath string
	lock, socket         os.FileInfo
	lockFile             *os.File
	pid                  int
}

var managedXvfbOwned sync.Map // display string -> managedXvfbFiles

func managedXvfbPaths(display string) (string, string, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(display, ":"))
	if err != nil || n < 0 || fmt.Sprintf(":%d", n) != display {
		return "", "", fmt.Errorf("invalid display")
	}
	return fmt.Sprintf("/tmp/.X%d-lock", n), fmt.Sprintf("/tmp/.X11-unix/X%d", n), nil
}

func captureManagedXvfbFiles(display string, expectedPID int) error {
	lock, socket, err := managedXvfbPaths(display)
	if err != nil {
		return err
	}
	rec, err := captureXvfbFiles(lock, socket)
	if err != nil {
		return err
	}
	if rec.pid != expectedPID {
		_ = rec.lockFile.Close()
		return fmt.Errorf("X display lock belongs to another process")
	}
	managedXvfbOwned.Store(display, rec)
	return nil
}

func captureXvfbFiles(lock, socket string) (managedXvfbFiles, error) {
	lockInfo, err := os.Lstat(lock)
	if err != nil {
		return managedXvfbFiles{}, err
	}
	if !lockInfo.Mode().IsRegular() {
		return managedXvfbFiles{}, fmt.Errorf("X lock is not regular")
	}
	f, err := os.Open(lock)
	if err != nil {
		return managedXvfbFiles{}, err
	}
	openedInfo, err := f.Stat()
	if err != nil || !os.SameFile(openedInfo, lockInfo) {
		_ = f.Close()
		return managedXvfbFiles{}, fmt.Errorf("X lock changed during capture")
	}
	b := make([]byte, 32)
	nRead, err := f.Read(b)
	if err != nil {
		_ = f.Close()
		return managedXvfbFiles{}, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b[:nRead])))
	if err != nil || pid <= 0 {
		_ = f.Close()
		return managedXvfbFiles{}, fmt.Errorf("invalid X lock PID")
	}
	socketInfo, err := os.Lstat(socket)
	if err != nil && !os.IsNotExist(err) {
		_ = f.Close()
		return managedXvfbFiles{}, err
	}
	return managedXvfbFiles{lockPath: lock, socketPath: socket, lock: lockInfo, lockFile: f, socket: socketInfo, pid: pid}, nil
}

func cleanupManagedXvfbFiles(display string) {
	value, ok := managedXvfbOwned.LoadAndDelete(display)
	if !ok {
		return
	}
	cleanupOwnedXvfbFiles(value.(managedXvfbFiles), pidAlive)
}

func stopManagedXvfbBeforeReaper(cmd *exec.Cmd, display string) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	cleanupManagedXvfbFiles(display)
}

func cleanupOwnedXvfbFiles(rec managedXvfbFiles, alive func(int) bool) {
	if rec.lockFile != nil {
		defer rec.lockFile.Close()
	}
	if rec.pid <= 0 || alive(rec.pid) {
		return
	}
	// The lock must still be the exact inode captured at launch, still name
	// the same dead PID, and not be a symlink. Otherwise leave both paths.
	info, err := os.Lstat(rec.lockPath)
	if err != nil && !os.IsNotExist(err) {
		return
	}
	if err == nil {
		if rec.lock == nil || !os.SameFile(info, rec.lock) {
			return
		}
		b, err := os.ReadFile(rec.lockPath)
		if err != nil || strings.TrimSpace(string(b)) != strconv.Itoa(rec.pid) {
			return
		}
	}
	if rec.socket != nil {
		if socket, err := os.Lstat(rec.socketPath); err == nil && os.SameFile(socket, rec.socket) {
			_ = os.Remove(rec.socketPath)
		}
	}
	if err == nil {
		_ = os.Remove(rec.lockPath)
	}
}
