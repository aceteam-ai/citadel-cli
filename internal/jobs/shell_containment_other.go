//go:build !linux && !windows

package jobs

import (
	"errors"
	"runtime"
)

// openShellContainment always fails here: these platforms have process groups
// and sessions, which a child can leave, and nothing that holds a process tree.
func openShellContainment() (shellContainment, error) {
	return nil, errors.New(runtime.GOOS + " cannot contain a process tree")
}
