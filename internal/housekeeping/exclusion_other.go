//go:build !linux && !darwin

package housekeeping

import "os"

func lockCooperativeTarget(*os.Root, string, bool) (*os.File, error) {
	return nil, ErrExclusionUnsupported
}

func duplicateCooperativeLease(*os.File) (*os.File, error) {
	return nil, ErrExclusionUnsupported
}
