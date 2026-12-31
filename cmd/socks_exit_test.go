package cmd

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/socks"
	"github.com/aceteam-ai/citadel-cli/services"
)

func TestParseExitTarget(t *testing.T) {
	cases := []struct {
		in       string
		wantPeer string
		wantPort int
		wantErr  bool
	}{
		{in: "gpu-node-1", wantPeer: "gpu-node-1", wantPort: services.EgressRelayPort},
		{in: "gpu-node-1:9000", wantPeer: "gpu-node-1", wantPort: 9000},
		{in: "100.64.0.5", wantPeer: "100.64.0.5", wantPort: services.EgressRelayPort},
		{in: "100.64.0.5:7000", wantPeer: "100.64.0.5", wantPort: 7000},
		{in: "fd7a:115c:a1e0::1", wantPeer: "fd7a:115c:a1e0::1", wantPort: services.EgressRelayPort},
		{in: "[fd7a:115c:a1e0::1]:7000", wantPeer: "fd7a:115c:a1e0::1", wantPort: 7000},
		{in: "", wantErr: true},
		{in: ":7000", wantErr: true},
		{in: "node:0", wantErr: true},
		{in: "node:70000", wantErr: true},
		{in: "node:abc", wantErr: true},
		{in: "[fd7a::1", wantErr: true},
	}
	for _, tc := range cases {
		peer, port, err := parseExitTarget(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("parseExitTarget(%q) = %q, %d; want error", tc.in, peer, port)
			}
			continue
		}
		if err != nil || peer != tc.wantPeer || port != tc.wantPort {
			t.Errorf("parseExitTarget(%q) = %q, %d, %v; want %q, %d", tc.in, peer, port, err, tc.wantPeer, tc.wantPort)
		}
	}
}

// TestExitRelayDialerTunnelsThroughRelay drives the full client chain: the
// local SOCKS5 server, the exit dialer, and a stand-in relay. It pins that
// the only address dialed locally (the mesh dial) is the relay, and that the
// relay receives the target hostname unresolved.
func TestExitRelayDialerTunnelsThroughRelay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Echo target, reachable only by the relay.
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }() //nolint:errcheck
		}
	}()

	// Stand-in relay: records the target it is asked for, then dials the echo.
	var mu sync.Mutex
	var relayTargets []string
	relay, err := socks.New(socks.Options{Dialer: func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		relayTargets = append(relayTargets, addr)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, echoLn.Addr().String())
	}})
	if err != nil {
		t.Fatal(err)
	}
	relayLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go relay.Serve(ctx, relayLn) //nolint:errcheck

	// The "mesh" dial: the relay is given a mesh-looking address, which this
	// stand-in maps to the local relay listener and records.
	const relayMeshAddr = "100.64.0.9:7861"
	var meshDials []string
	meshDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		meshDials = append(meshDials, addr)
		mu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, relayLn.Addr().String())
	}
	exitDial, err := exitRelayDialer(relayMeshAddr, meshDial)
	if err != nil {
		t.Fatal(err)
	}

	local, err := socks.New(socks.Options{Dialer: exitDial})
	if err != nil {
		t.Fatal(err)
	}
	localLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go local.Serve(ctx, localLn) //nolint:errcheck

	// A SOCKS5 client asks the local proxy for a hostname target.
	conn, err := exitRelayDialerForTest(localLn.Addr().String(), "example.invalid:443")
	if err != nil {
		t.Fatalf("dial through chain: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo = %q, %v", buf, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(meshDials) != 1 || meshDials[0] != relayMeshAddr {
		t.Fatalf("mesh dials = %v; want only the relay %s", meshDials, relayMeshAddr)
	}
	if len(relayTargets) != 1 || relayTargets[0] != "example.invalid:443" {
		t.Fatalf("relay targets = %v; want the unresolved hostname", relayTargets)
	}
}

// exitRelayDialerForTest is a plain SOCKS5 client to the local proxy, built
// from the same exit dialer with an ordinary TCP forward dial.
func exitRelayDialerForTest(proxyAddr, target string) (net.Conn, error) {
	var d net.Dialer
	dial, err := exitRelayDialer(proxyAddr, d.DialContext)
	if err != nil {
		return nil, err
	}
	return dial(context.Background(), "tcp", target)
}

func TestExitRelayDialerReportsRelayFailure(t *testing.T) {
	dial, err := exitRelayDialer("100.64.0.9:7861", func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: network, Err: io.ErrUnexpectedEOF}
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dial(context.Background(), "tcp", "example.invalid:443"); err == nil {
		t.Fatal("expected an error when the relay cannot be reached")
	}
}
