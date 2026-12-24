//go:build !linux && !windows

package cirunner

import (
	"context"
)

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
