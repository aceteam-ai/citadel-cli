//go:build linux

package cmd

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

// processOwnerUID reports the user id a running process belongs to, read from the
// owner of its /proc entry.
func processOwnerUID(pid int) (uint32, bool) {
	info, err := os.Stat("/proc/" + strconv.Itoa(pid))
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// fileOwnerUID reports the user id that owns path.
func fileOwnerUID(path string) (uint32, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, errors.New("owner not available")
	}
	return st.Uid, nil
}
