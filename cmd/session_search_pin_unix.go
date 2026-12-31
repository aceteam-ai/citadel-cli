//go:build !windows

package cmd

import (
	"os"
	"syscall"
)

// sessionSearchPinFileTrusted decides whether config.yaml may supply the
// SESSION_SEARCH owner pin: owned by the worker's own user or by root, and not
// writable by group or others, so no other local account can set the pin.
func sessionSearchPinFileTrusted(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	ownerOK := int(st.Uid) == os.Geteuid() || st.Uid == 0
	return ownerOK && info.Mode().Perm()&0o022 == 0
}
