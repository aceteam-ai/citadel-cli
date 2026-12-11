//go:build unix

package jobs

import (
	"os"
	"syscall"
)

// wholeFileOpenFlags opens without blocking so a FIFO or device in the
// workspace cannot wedge the worker before the regular-file check runs.
const wholeFileOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK
