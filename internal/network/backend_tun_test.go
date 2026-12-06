// internal/network/backend_tun_test.go
// Focused coverage for the TUN backend's context handling. The in-process
// LocalBackend status call has no context parameter, so Status must bound it
// itself rather than leaving callers such as GetIPsContext stuck on a lock.
package network

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"tailscale.com/ipn/ipnstate"
)

func TestTunBackendStatusCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := (&tunBackend{}).Status(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Status canceled context error = %v, want context.Canceled", err)
	}
}

func TestTunBackendStatusDeadline(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	b := &tunBackend{statusFn: func() *ipnstate.Status {
		close(started)
		<-release
		return &ipnstate.Status{}
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	begin := time.Now()
	_, err := b.Status(ctx)
	elapsed := time.Since(begin)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked Status error = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("blocked Status did not invoke the status source")
	}
	if elapsed > time.Second {
		t.Fatalf("blocked Status exceeded deadline: %s", elapsed)
	}
}

func TestTunBackendStatusHealthy(t *testing.T) {
	want := &ipnstate.Status{Self: &ipnstate.PeerStatus{
		TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.9")},
	}}
	b := &tunBackend{statusFn: func() *ipnstate.Status { return want }}

	got, err := b.Status(context.Background())
	if err != nil {
		t.Fatalf("healthy Status error = %v", err)
	}
	if got != want {
		t.Fatalf("healthy Status = %p, want %p", got, want)
	}
}

func TestTunBackendStatusDeadlineThroughGetIPsContext(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	b := &tunBackend{statusFn: func() *ipnstate.Status {
		<-release
		return &ipnstate.Status{}
	}}
	server := &NetworkServer{backend: b, mode: ModeTUN}

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	begin := time.Now()
	_, err := server.GetIPsContext(ctx)
	elapsed := time.Since(begin)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GetIPsContext error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("GetIPsContext exceeded deadline: %s", elapsed)
	}
}
