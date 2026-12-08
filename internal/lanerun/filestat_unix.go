//go:build !windows

package lanerun

import (
	"os"
	"syscall"
)

// linkCount is the number of hard links to the file (1 when unknown).
func linkCount(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Nlink)
	}
	return 1
}

// trustedOwner reports whether the file is owned by this user or root.
func trustedOwner(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && (st.Uid == uint32(os.Geteuid()) || st.Uid == 0)
}

// userOwner reports whether the file is owned by this user exactly, not by root
// and not by anyone else. The startup sweep only removes what this user's own
// processes created.
func userOwner(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid())
}
