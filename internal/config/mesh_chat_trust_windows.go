//go:build windows

package config

import "os"

// meshChatFileTrusted is always true on Windows: the client socket is Linux
// only, so the allowlist is never consulted there.
func meshChatFileTrusted(os.FileInfo) bool { return true }

func meshChatDirTrusted(os.FileInfo) bool { return true }
