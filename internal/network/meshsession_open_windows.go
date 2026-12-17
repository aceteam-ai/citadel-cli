//go:build windows

// internal/network/meshsession_open_windows.go
package network

import "os"

// openMeshSessionMarker opens a marker on Windows. There is no O_NOFOLLOW
// equivalent in os.Open, so the caller's Lstat regular-file check is the
// type/symlink guard here. A path swapped between that Lstat and this open can
// still slip through; that residual TOCTOU window is accepted on Windows.
func openMeshSessionMarker(path string) (*os.File, error) {
	return os.Open(path)
}
