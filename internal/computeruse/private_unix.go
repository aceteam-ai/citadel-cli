//go:build !windows

package computeruse

import (
	"errors"
	"os"
	"syscall"
)

// checkPrivate refuses a file or directory that group or others can reach, or
// that another user owns.
func checkPrivate(info os.FileInfo) error {
	if info.Mode().Perm()&0o077 != 0 {
		return errors.New("is accessible by group or others; restrict it to the owner (chmod 600)")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return errors.New("is not owned by the current user")
	}
	return nil
}

// openNoFollow opens path read-only without following a final symlink and
// without blocking on a FIFO. The caller checks the descriptor, not the path.
func openNoFollow(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("cannot open the token file (it must exist and must not be a symlink)")
	}
	return f, nil
}
