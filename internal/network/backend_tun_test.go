// internal/network/backend_tun_test.go
// Focused coverage for the TUN backend's context handling. The in-process
// LocalBackend status call has no context parameter, so Status must bound it
// itself rather than leaving callers such as GetIPsContext stuck on a lock.
package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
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

func TestTunBackendTailscaleIPsBounded(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	b := &tunBackend{statusFn: func() *ipnstate.Status {
		<-release
		return &ipnstate.Status{}
	}}

	type result struct{ v4, v6 netip.Addr }
	done := make(chan result, 1)
	go func() {
		v4, v6 := b.TailscaleIPs()
		done <- result{v4: v4, v6: v6}
	}()

	select {
	case got := <-done:
		if got.v4.IsValid() || got.v6.IsValid() {
			t.Fatalf("stalled TailscaleIPs returned %v/%v, want invalid addresses", got.v4, got.v6)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("TailscaleIPs did not return while the backend was stalled")
	}
}

func TestTunBackendStatusCoalescesConcurrent(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once

	b := &tunBackend{statusFn: func() *ipnstate.Status {
		calls.Add(1)
		once.Do(func() { close(started) })
		<-release
		return &ipnstate.Status{BackendState: "Running"}
	}}

	const callers = 8
	ready := make(chan struct{}, callers)
	var wg sync.WaitGroup
	wg.Add(callers)
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			ready <- struct{}{}
			st, err := b.Status(context.Background())
			if err != nil {
				errs <- err
				return
			}
			if st == nil || st.BackendState != "Running" {
				errs <- fmt.Errorf("unexpected status %v", st)
			}
		}()
	}
	for i := 0; i < callers; i++ {
		<-ready
	}

	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		wg.Wait()
		t.Fatal("status lookup never started")
	}

	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		close(release)
		wg.Wait()
		t.Fatalf("concurrent Status calls invoked the backend %d times, want 1", got)
	}

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("backend invoked %d times, want exactly 1", got)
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
