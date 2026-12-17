//go:build !windows

package serve

import (
	"os"
	"syscall"
)

const platformSupported = true

func fileInode(info os.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Ino), true
}
