//go:build !linux

package meshclient

import (
	"context"
	"errors"
)

// ErrNotLoopback exists for API parity with the Linux build.
var ErrNotLoopback = errors.New("mesh chat HTTP endpoint must bind 127.0.0.1")

// ServeLoopback always refuses off Linux: the owning uid of a loopback
// connection is read from the Linux kernel socket table.
func ServeLoopback(context.Context, LoopbackConfig) error {
	return errors.New("mesh chat HTTP endpoint is only supported on Linux")
}
