//go:build !windows

package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

type permissionLock struct{ f *os.File }

func acquirePermissionLock(path, owner string) (*permissionLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("create permission lock directory: %w", err)
	}
	f, err := openPermissionLock(path, owner)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, errPermissionLockBusy
		}
		return nil, fmt.Errorf("lock permissions: %w", err)
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("permission lock is not a regular file")
	}
	if err == nil {
		var pathInfo os.FileInfo
		pathInfo, err = os.Stat(path)
		if err == nil && !os.SameFile(info, pathInfo) {
			err = errPermissionLockBusy
		}
	}
	if err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
		return nil, err
	}
	return &permissionLock{f: f}, nil
}

func openPermissionLock(path, owner string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err == nil {
		return os.NewFile(uintptr(fd), path), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("open permission lock: %w", err)
	}
	// Set ownership before publishing the inode so a privileged worker never
	// exposes a briefly root-owned lock to a concurrent unprivileged writer.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".permissions-lock-*")
	if err != nil {
		return nil, fmt.Errorf("create permission lock: %w", err)
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := os.Stat(owner); errors.Is(err, fs.ErrNotExist) {
		owner = filepath.Dir(path)
	} else if err != nil {
		return nil, fmt.Errorf("stat permissions owner: %w", err)
	}
	if err := keepOwner(tmp, owner); err != nil {
		return nil, err
	}
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("publish permission lock: %w", err)
	}
	fd, err = syscall.Open(path, syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open permission lock: %w", err)
	}
	return os.NewFile(uintptr(fd), path), nil
}

func (l *permissionLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}
