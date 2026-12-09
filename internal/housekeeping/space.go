package housekeeping

import (
	"errors"
	"math"
	"os"
)

var (
	ErrSpaceInput       = errors.New("housekeeping_space_input_invalid")
	ErrSpaceRead        = errors.New("housekeeping_space_read_failed")
	ErrSpaceUnsupported = errors.New("housekeeping_space_platform_unsupported")
)

// AvailableSpace reads unprivileged free bytes on the filesystem containing an
// explicitly opened root. It does not discover targets, authorize cleanup or
// retain mount names. The caller owns and closes root.
func AvailableSpace(root *os.Root) (uint64, error) {
	if root == nil {
		return 0, ErrSpaceInput
	}
	return availableSpace(root)
}

func checkedAvailableBlocks(blocks, blockSize uint64) (uint64, error) {
	if blockSize == 0 || blocks > math.MaxUint64/blockSize {
		return 0, ErrSpaceRead
	}
	return blocks * blockSize, nil
}
