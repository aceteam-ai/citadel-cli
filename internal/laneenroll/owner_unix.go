//go:build !windows

package laneenroll

import (
	"os"
	"syscall"
)

// ownedPrivate reports whether info is owned by this process's user and grants
// nothing to group or other.
func ownedPrivate(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && info.Mode().Perm()&0o077 == 0
}
