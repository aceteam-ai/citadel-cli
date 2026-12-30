//go:build !linux

package cdppipe

import (
	"errors"
	"net"
	"os"
)

// Supported reports whether this OS can launch a browser on a pipe.
const Supported = false

// NewPair is Linux only for now.
func NewPair() (in, out net.Conn, child []*os.File, err error) {
	return nil, nil, nil, errors.New("browser automation pipe is not supported on this OS")
}
