//go:build linux

package cmd

import (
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
