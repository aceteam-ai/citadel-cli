//go:build linux || darwin

package housekeeping

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func lockCooperativeTarget(root *os.Root, name string, exclusive bool) (*os.File, error) {
	dir, err := root.Stat(".")
	if err != nil || !dir.IsDir() || dir.Mode().Perm() != 0700 || !journalOwner(dir) {
		return nil, ErrExclusionInput
	}
	if entry, err := root.Lstat(name); err == nil {
		if !validExclusionFile(entry) {
			return nil, ErrExclusionInput
		}
	} else if !os.IsNotExist(err) {
		return nil, ErrExclusionIO
	}
	f, err := root.OpenFile(name, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, ErrExclusionIO
	}
	valid := false
	defer func() {
		if !valid {
			_ = f.Close()
		}
	}()
	opened, statErr := f.Stat()
	entry, linkErr := root.Lstat(name)
	if statErr != nil || linkErr != nil || !validExclusionFile(opened) || !validExclusionFile(entry) || !os.SameFile(opened, entry) {
		return nil, ErrExclusionInput
	}
	mode := unix.LOCK_SH | unix.LOCK_NB
	if exclusive {
		mode = unix.LOCK_EX | unix.LOCK_NB
	}
	if err := unix.Flock(int(f.Fd()), mode); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, ErrExclusionBusy
		}
		return nil, ErrExclusionIO
	}
	valid = true
	return f, nil
}

func validExclusionFile(info os.FileInfo) bool {
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0600 || !journalOwner(info) {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}

func duplicateCooperativeLease(file *os.File) (*os.File, error) {
	fd, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, ErrExclusionIO
	}
	return os.NewFile(uintptr(fd), file.Name()), nil
}
