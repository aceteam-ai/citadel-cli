//go:build linux

package jobs

import (
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Open the existing leaf without following a symlink, even if it was replaced
// between the earlier Lstat and the create-only publication attempt.
func objectPullExistingMatches(root *os.Root, dest string, size int64, want []byte) bool {
	parent, err := objectPullParent(root, dest, false)
	if err != nil {
		return false
	}
	defer parent.Close()
	fd, err := unix.Openat(int(parent.Fd()), filepath.Base(dest), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(fd), "OBJECT_PULL existing destination")
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Size() != size {
		return false
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, io.LimitReader(f, size+1), make([]byte, 64<<10))
	if err != nil || n != size {
		return false
	}
	after, err := f.Stat()
	return err == nil && os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime() == after.ModTime() && bytes.Equal(h.Sum(nil), want)
}

func objectPullEnsureParent(root *os.Root, dest string) error {
	parent, err := objectPullParent(root, dest, true)
	if err != nil {
		return err
	}
	return parent.Close()
}

func objectPullPublish(root *os.Root, staging *os.File, dest string) error {
	parent, err := objectPullParent(root, dest, false)
	if err != nil {
		return err
	}
	defer parent.Close()
	if err := fileFetchLinkFD(staging, parent, filepath.Base(dest)); err != nil {
		return err
	}
	return parent.Sync()
}

// Walk each parent descriptor without following any symlink component. Reopen
// from os.Root at publication so a moved ancestor cannot redirect the lookup.
func objectPullParent(root *os.Root, dest string, create bool) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	parentPath := filepath.Dir(dest)
	if parentPath == "." {
		return dir, nil
	}
	for _, name := range strings.Split(parentPath, string(os.PathSeparator)) {
		fd, openErr := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if openErr == unix.ENOENT && create {
			if mkdirErr := unix.Mkdirat(int(dir.Fd()), name, 0700); mkdirErr != nil && mkdirErr != unix.EEXIST {
				dir.Close()
				return nil, mkdirErr
			}
			fd, openErr = unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		}
		if openErr != nil {
			dir.Close()
			return nil, openErr
		}
		next := os.NewFile(uintptr(fd), "OBJECT_PULL parent")
		dir.Close()
		dir = next
	}
	return dir, nil
}
