//go:build !windows

package botprofile

import (
	"os"
	"syscall"
)

// checkLegacyDir requires a real directory (not a symlink) owned by the running
// user with no group or other access. The host meeting bot creates the dir
// 0700, so anything looser was changed by something else.
func checkLegacyDir(fi os.FileInfo) error {
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return ErrLegacyUnsafe
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return ErrLegacyUnsafe
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return ErrLegacyUnsafe
	}
	return nil
}
