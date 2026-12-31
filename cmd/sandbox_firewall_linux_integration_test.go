//go:build linux && integration

package cmd

import (
	"context"
	"testing"
	"time"
)

func TestSandboxFirewallLiveProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sandboxFirewallReady(ctx); err != nil {
		t.Fatalf("installed host-input firewall is not verifiable: %v", err)
	}
}
