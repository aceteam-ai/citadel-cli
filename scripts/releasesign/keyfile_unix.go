//go:build unix

package main

import (
	"errors"
	"io"
	"os"
	"syscall"
)

// keyOwnerUID is the uid a key file must belong to. A test replaces it to
// prove the owner check.
var keyOwnerUID = os.Geteuid

// readKeyFile opens path once without following a final symlink and judges the
// opened descriptor, so the file checked is the file read. It must be a
// regular file owned by this user, no larger than maxSize and carry none of
// the forbidden permission bits. O_NONBLOCK keeps a planted FIFO from
// blocking the open.
func readKeyFile(path string, maxSize int64, forbidden os.FileMode) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxSize ||
		info.Mode().Perm()&forbidden != 0 || int64(stat.Uid) != int64(keyOwnerUID()) {
		return nil, errors.New("key file refused")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errors.New("key file changed while reading")
	}
	return data, nil
}
