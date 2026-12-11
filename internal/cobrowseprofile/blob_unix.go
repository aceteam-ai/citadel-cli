//go:build !windows

package cobrowseprofile

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// readSealedBlob reads the sealed profile blob at path without following a
// symlink, without letting a terminal device swapped in for it become our
// controlling terminal, and without blocking on a FIFO or device, then refuses
// anything that is not a regular file. The read is bounded by
// maxSealedBlobBytes. A missing blob is reported as os.ErrNotExist so
// Materialize can treat first use as an empty profile.
func readSealedBlob(path string) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	// O_NONBLOCK makes open(2) return immediately when path is a FIFO instead
	// of waiting for a writer; the Fstat type check below then refuses it.
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, errors.New("cobrowseprofile: store blob is not a regular file")
	}
	if st.Size < 0 || st.Size > maxSealedBlobBytes {
		return nil, errors.New("cobrowseprofile: store blob is too large")
	}
	return readBoundedBlob(f)
}
