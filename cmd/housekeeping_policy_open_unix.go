//go:build linux || darwin

package cmd

import (
	"errors"
	"os"
	"syscall"
)

// A nonblocking, no-follow open keeps a replaced FIFO or symlink from making
// a live doctor request block or read outside the declared policy path.
func openHousekeepingPolicy(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = syscall.Close(fd)
		return nil, errors.New("housekeeping_policy_open_failed")
	}
	return file, nil
}

// housekeepingPolicyTrusted holds the policy file to the journal's owner rule:
// it decides which directories are walked and where Git runs, so only a
// regular file owned by this user that no group or other user can write counts.
func housekeepingPolicyTrusted(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && info.Mode().Perm()&0022 == 0 &&
		stat.Uid == uint32(os.Geteuid())
}
