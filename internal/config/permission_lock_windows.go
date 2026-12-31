//go:build windows

package config

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

type permissionLock struct{ f *os.File }

func acquirePermissionLock(path, _ string) (*permissionLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("create permission lock directory: %w", err)
	}
	// On Windows the new file inherits its ACL from the config directory.
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, fmt.Errorf("open permission lock: %w", err)
	}
	var overlapped windows.Overlapped
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &overlapped)
	if err != nil {
		f.Close()
		if err == windows.ERROR_LOCK_VIOLATION {
			return nil, errPermissionLockBusy
		}
		return nil, fmt.Errorf("lock permissions: %w", err)
	}
	return &permissionLock{f: f}, nil
}

func (l *permissionLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	var overlapped windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(l.f.Fd()), 0, 1, 0, &overlapped)
	_ = l.f.Close()
	l.f = nil
}
