//go:build windows

package cmd

import "os"

// sessionSearchPinFileTrusted has no POSIX owner or mode to check on Windows,
// where the node config directory's ACL protects the file. The caller still
// refuses anything that is not a regular file.
func sessionSearchPinFileTrusted(os.FileInfo) bool { return true }
