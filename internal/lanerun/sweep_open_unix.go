//go:build !windows

package lanerun

import (
	"os"
	"syscall"
)

// openRunOwnerFile opens a run directory's owner marker for reading after the
// directory itself was opened as a root. O_NONBLOCK means a marker swapped for a
// pipe after the directory entry was checked cannot hang the sweep; the type is
// checked on the opened descriptor.
func openRunOwnerFile(r *os.Root, name string) (*os.File, error) {
	return r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
