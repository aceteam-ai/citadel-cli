//go:build !linux && !darwin

package housekeeping

import "os"

func availableSpace(_ *os.Root) (uint64, error) { return 0, ErrSpaceUnsupported }
