//go:build linux || darwin

package housekeeping

import (
	"os"

	"golang.org/x/sys/unix"
)

func availableSpace(root *os.Root) (uint64, error) {
	f, err := root.Open(".")
	if err != nil {
		return 0, ErrSpaceRead
	}
	var stat unix.Statfs_t
	statErr := unix.Fstatfs(int(f.Fd()), &stat)
	closeErr := f.Close()
	if statErr != nil || closeErr != nil || stat.Bsize <= 0 {
		return 0, ErrSpaceRead
	}
	return checkedAvailableBlocks(stat.Bavail, uint64(stat.Bsize))
}
