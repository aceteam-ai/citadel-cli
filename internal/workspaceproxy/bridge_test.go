package workspaceproxy

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

func TestBridgeRoutesOnlyThroughNodeGuard(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "egress.sock")
	unixListener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(socket, 0600); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	var dials atomic.Int64
	guard, err := browserurl.StartEgressGuardWithOptions(browserurl.EgressGuardOptions{
		Listener:    unixListener,
		HoldTraffic: true,
		Interfaces: func() ([]netip.Prefix, error) {
			return []netip.Prefix{netip.MustParsePrefix("198.51.100.7/24")}, nil
		},
		Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "mixed.test" {
				return []netip.Addr{netip.MustParseAddr("203.0.113.10"), netip.MustParseAddr("10.0.0.1")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		},
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "203.0.113.10:80" {
				t.Errorf("guard dialed unchecked address %q", address)
			}
			dials.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	bridgeListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridgeDone := make(chan error, 1)
	go func() { bridgeDone <- ServeBridge(ctx, socket, bridgeListener) }()
	defer func() {
		cancel()
		select {
		case err := <-bridgeDone:
			if err != nil {
				t.Errorf("bridge stopped: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("bridge did not stop")
		}
	}()
	proxyURL, _ := url.Parse("http://" + bridgeListener.Addr().String())
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}, Timeout: 3 * time.Second}
	check := func(raw string, want int) {
		t.Helper()
		resp, err := client.Get(raw)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s: status %d, want %d", raw, resp.StatusCode, want)
		}
	}
	check(guard.CanaryURL(), http.StatusNoContent)
	if !guard.CanarySeen() {
		t.Fatal("canary did not pass through the node guard")
	}
	check("http://public.test/", http.StatusForbidden)
	if dials.Load() != 0 {
		t.Fatal("outbound dial before canary release")
	}
	guard.AllowTraffic()
	for _, host := range []string{"10.0.0.1", "169.254.1.1", "100.64.0.1", "198.51.100.7", "198.51.100.9", "mixed.test"} {
		check("http://"+host+"/", http.StatusForbidden)
	}
	if dials.Load() != 0 {
		t.Fatal("refused destination reached the dialer")
	}
	check("http://public.test/", http.StatusNoContent)
	if dials.Load() != 1 {
		t.Fatalf("public request made %d checked dials", dials.Load())
	}
}

func TestBridgeRefusesNonLoopbackListener(t *testing.T) {
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "bad.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := ServeBridge(context.Background(), "/tmp/egress.sock", listener); err == nil {
		t.Fatal("bridge accepted a non-loopback listener")
	}
}

func TestShimCanaryPassesThroughHeldNodeGuard(t *testing.T) {
	guard, err := StartNodeGuard(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer guard.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ServeBridgeWithCanary(ctx, guard.Socket(), listener, guard.CanaryURL()) }()
	deadline := time.After(3 * time.Second)
	for !guard.CanarySeen() {
		select {
		case err := <-done:
			t.Fatalf("shim exited before canary: %v", err)
		case <-deadline:
			t.Fatal("canary did not reach node guard")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := guard.ReleaseAfterCanary(); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestShimRefusesInvalidCanaryBeforeStartingBridge(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, canary := range []string{"http://example.test/", "https://route.egress-canary.invalid/", "invalid"} {
		if err := ServeBridgeWithCanary(context.Background(), "/run/egress.sock", listener, canary); err == nil {
			t.Fatalf("accepted invalid canary %q", canary)
		}
	}
}
