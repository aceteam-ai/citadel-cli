//go:build !unix

package main

import (
	"errors"
	"io"
	"os"
)

// readKeyFile refuses a symlink and requires the opened file to be the one
// checked. This platform has no uid or meaningful mode bits, so there is no
// owner or permission check; the attestation keys are used on macOS.
func readKeyFile(path string, maxSize int64, _ os.FileMode) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("key file refused")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !os.SameFile(before, info) || !info.Mode().IsRegular() ||
		info.Size() <= 0 || info.Size() > maxSize {
		return nil, errors.New("key file refused")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errors.New("key file changed while reading")
	}
	return data, nil
}
