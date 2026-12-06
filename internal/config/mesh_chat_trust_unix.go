//go:build !windows

package config

import (
	"os"
	"syscall"
)

// meshChatFileTrusted reports whether only this user (or root) can change the
// file: no group/other write bit, and an owner that is this user or root.
func meshChatFileTrusted(info os.FileInfo) bool {
	if info.Mode().Perm()&0o022 != 0 {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(st.Uid) == os.Getuid() || st.Uid == 0
}

// meshChatDirTrusted reports whether only this user (or root) can add, remove or
// rename entries in the directory: no group/other write bit and an owner that is
// this user or root.
func meshChatDirTrusted(info os.FileInfo) bool {
	return meshChatFileTrusted(info)
}
