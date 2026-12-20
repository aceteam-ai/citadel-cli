//go:build !linux

package cirunner

import (
	"context"
	"errors"
)

// ErrUnsupportedPlatform is returned on platforms without the CI runner role.
// The handoff socket's peer check relies on Linux SO_PEERCRED.
var ErrUnsupportedPlatform = errors.New("the ci-runner role is only supported on Linux")

// HandoffServer is unavailable off Linux.
type HandoffServer struct {
	Path      string
	GID       int
	AllowUIDs []int
	Handle    func(ctx context.Context, req Request) Response
	Log       func(format string, args ...any)
}

// Serve always fails off Linux.
func (h *HandoffServer) Serve(ctx context.Context) error { return ErrUnsupportedPlatform }

// Call always fails off Linux.
func Call(ctx context.Context, path string, req Request) (Response, error) {
	return Response{}, ErrUnsupportedPlatform
}

func CallFromUID(ctx context.Context, path string, expectedUID int, req Request) (Response, error) {
	return Response{}, ErrUnsupportedPlatform
}
