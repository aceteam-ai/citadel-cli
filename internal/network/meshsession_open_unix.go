//go:build !windows

// internal/network/meshsession_open_unix.go
package network

import (
	"os"

	"golang.org/x/sys/unix"
)

// openMeshSessionMarker opens a marker without following a symlink and
// without blocking open on a FIFO or device. The caller has already checked
// with Lstat that the path is a regular file; these flags close the TOCTOU
// window and keep a swapped-in special file from wedging the reader.
func openMeshSessionMarker(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), path), nil
}
