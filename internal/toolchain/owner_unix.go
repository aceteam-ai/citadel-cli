//go:build unix

package toolchain

import (
	"os"
	"syscall"
)

// ownerUID returns the uid that owns info. The boolean is false when the
// platform does not expose an owner, which callers treat as untrusted.
func ownerUID(info os.FileInfo) (uint32, bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return stat.Uid, true
}
