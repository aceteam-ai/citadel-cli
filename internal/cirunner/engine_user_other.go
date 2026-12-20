//go:build !linux

package cirunner

import (
	"context"
	"errors"
	"os/exec"
)

func wrapPodmanUserCommand(_ context.Context, _ *exec.Cmd, _, _ uint32, _ string) (*exec.Cmd, error) {
	return nil, errors.New("CI job account engine is supported only on Linux")
}
