//go:build windows

package computeruse

import (
	"errors"
	"os"
)

// Windows has no owner-only mode bits to verify, so every private-file check
// fails closed. A Windows target is a later slice.
var errWindows = errors.New("computer-use targets are not supported on Windows yet")

func checkPrivate(os.FileInfo) error        { return errWindows }
func openNoFollow(string) (*os.File, error) { return nil, errWindows }
