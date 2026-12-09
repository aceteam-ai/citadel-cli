//go:build windows

package lanerun

import "os"

// openRunOwnerFile has no O_NONBLOCK off Unix; the descriptor is still checked
// before a byte is read.
func openRunOwnerFile(r *os.Root, name string) (*os.File, error) {
	return r.OpenFile(name, os.O_RDONLY, 0)
}
