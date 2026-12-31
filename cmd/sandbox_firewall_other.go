//go:build !linux

package cmd

import (
	"context"
	"errors"
)

func sandboxFirewallReady(context.Context) error {
	return errors.New("sandbox host-input firewall requires Linux")
}
