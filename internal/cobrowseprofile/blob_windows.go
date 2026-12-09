//go:build windows

package cobrowseprofile

import (
	"errors"
	"fmt"
	"os"
)

// readSealedBlob reads the sealed profile blob at path, refusing a symlink or
// anything that is not a stable regular file, and bounds the read by
// maxSealedBlobBytes. A missing blob is reported as os.ErrNotExist so
// Materialize can treat first use as an empty profile.
func readSealedBlob(path string) ([]byte, error) {
	pathInfo, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	if pathInfo.Mode()&os.ModeSymlink != 0 || !pathInfo.Mode().IsRegular() {
		return nil, errors.New("cobrowseprofile: store blob is not a regular file")
	}
	if pathInfo.Size() < 0 || pathInfo.Size() > maxSealedBlobBytes {
		return nil, errors.New("cobrowseprofile: store blob is too large")
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	defer f.Close()
	openedInfo, statErr := f.Stat()
	currentInfo, lstatErr := os.Lstat(path)
	if statErr != nil || lstatErr != nil || !openedInfo.Mode().IsRegular() ||
		currentInfo.Mode()&os.ModeSymlink != 0 || !os.SameFile(openedInfo, currentInfo) {
		return nil, fmt.Errorf("cobrowseprofile: store blob is not a stable regular file")
	}
	if openedInfo.Size() < 0 || openedInfo.Size() > maxSealedBlobBytes {
		return nil, errors.New("cobrowseprofile: store blob is too large")
	}
	return readBoundedBlob(f)
}
