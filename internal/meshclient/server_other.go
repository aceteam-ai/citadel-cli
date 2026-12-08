//go:build !linux

package meshclient

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// ErrSocketUnsafe exists for API parity with the Linux build.
var ErrSocketUnsafe = errors.New("mesh chat client socket location is not safe")

// Config configures Serve.
type Config struct {
	Path        string
	AllowedUIDs []uint32
	Handler     http.Handler
	// MaxInFlight and BodyReadTimeout exist for API parity with the Linux build.
	MaxInFlight     int
	BodyReadTimeout time.Duration
	Logf            func(format string, args ...any)
}

// Supported reports whether this build can serve the client socket.
const Supported = false

// Serve always refuses off Linux: peer credentials on a local socket are the
// admission boundary and are only implemented for Linux (SO_PEERCRED).
func Serve(context.Context, Config) error {
	return errors.New("mesh chat client socket is only supported on Linux")
}
