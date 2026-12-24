//go:build !linux

package service

import (
	"context"
	"errors"
)

// ResetOwnRestartCounter is Linux only: launchd, the Windows SCM and the
// per-user Windows supervisor have no systemd-style restart step counter.
func ResetOwnRestartCounter(context.Context) error {
	return errors.New("restart counter reset is only supported under systemd")
}
