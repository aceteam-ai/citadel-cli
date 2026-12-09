//go:build linux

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
	// Linux reports block counts in fragment-size units. Bsize is the
	// optimal transfer size and can differ from Frsize on some filesystems.
	if statErr != nil || closeErr != nil || stat.Frsize <= 0 {
		return 0, ErrSpaceRead
	}
	return checkedAvailableBlocks(stat.Bavail, uint64(stat.Frsize))
}
