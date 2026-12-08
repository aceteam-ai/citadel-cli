// cmd/egress_relay_own_test.go
//
// citadel #2262: the egress relay never reaches this node's own addresses, on
// any port, whatever allow_lan says. These tests drive the real composition
// (egressRelayOwnAddr over platformLocalAddress), with only the interface and
// mesh address listings stubbed.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/egressrelay"
)

// ownRelayFixture stubs the node's own address listings so nothing here reads
// this machine's network state.
func ownRelayFixture(t *testing.T) {
	t.Helper()
	origAddrs, origMesh := platformInterfaceAddrs, platformMeshAddrs
	platformInterfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("203.0.113.5"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("10.23.0.5"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("fe80::9"), Mask: net.CIDRMask(64, 128)},
		}, nil
	}
	platformMeshAddrs = func(context.Context) ([]netip.Addr, bool, error) {
		return []netip.Addr{netip.MustParseAddr("100.64.0.9"), netip.MustParseAddr("fd00::9")}, true, nil
	}
	t.Cleanup(func() { platformInterfaceAddrs, platformMeshAddrs = origAddrs, origMesh })
}

type countingDial struct{ calls atomic.Int32 }

func (c *countingDial) dial(context.Context, string, string) (net.Conn, error) {
	c.calls.Add(1)
	a, b := net.Pipe()
	b.Close()
	return a, nil
}

func TestEgressRelayRefusesEveryOwnAddressOnAnyPortInBothModes(t *testing.T) {
	ownRelayFixture(t)
	// 9222 is the legacy co-browse debug port, 45678 stands for an ephemeral
	// debug or lane port, 8443/8080 for the gateway and status defaults, 443
	// for an ordinary port. None of them is listed anywhere.
	ports := []int{9222, 45678, 8443, 8080, 443, 22}
	hosts := []string{
		"127.0.0.1", "127.9.8.7", "[::1]", "0.0.0.0", "[::]",
		"[::ffff:127.0.0.1]", "[::ffff:0.0.0.0]",
		"203.0.113.5", "[::ffff:203.0.113.5]", "10.23.0.5",
		"100.64.0.9", "[fd00::9]", "[fe80::9%eth0]", "localhost",
	}
	for _, lan := range []bool{true, false} {
		for _, port := range ports {
			for _, host := range hosts {
				target := fmt.Sprintf("%s:%d", host, port)
				cd := &countingDial{}
				dial := egressrelay.PolicyDialer(cd.dial, func() bool { return lan }, egressRelayOwnAddr)
				conn, err := dial(context.Background(), "tcp", target)
				if err == nil {
					conn.Close()
				}
				if err == nil || cd.calls.Load() != 0 {
					t.Errorf("allow_lan=%v target %s was reached (err=%v)", lan, target, err)
					continue
				}
				// With allow_lan on only the own-address guard can refuse these.
				if lan && !errors.Is(err, egressrelay.ErrOwnAddress) {
					t.Errorf("allow_lan=true target %s: error = %v, want ErrOwnAddress", target, err)
				}
			}
		}
	}
}

func TestEgressRelayStillReachesOtherHostsWithAllowLAN(t *testing.T) {
	ownRelayFixture(t)
	for _, target := range []string{
		"10.23.0.6:9222",  // another LAN host on the co-browse debug port
		"10.23.0.6:18080", // another LAN host
		"[fd00::7]:8443",  // another mesh-range host
		"192.168.7.7:22",
		"100.64.1.2:443", // a peer on the mesh
		"[::ffff:10.23.0.6]:18444",
		"203.0.113.6:45678", // next to this node's address, not it
	} {
		cd := &countingDial{}
		dial := egressrelay.PolicyDialer(cd.dial, func() bool { return true }, egressRelayOwnAddr)
		conn, err := dial(context.Background(), "tcp", target)
		if err != nil {
			t.Errorf("target %s refused: %v", target, err)
			continue
		}
		conn.Close()
		if cd.calls.Load() != 1 {
			t.Errorf("target %s: dial calls = %d, want 1", target, cd.calls.Load())
		}
	}
}

func TestEgressRelayFailsClosedWhenOwnAddressesUnknown(t *testing.T) {
	ownRelayFixture(t)
	platformInterfaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("interfaces unavailable") }
	cd := &countingDial{}
	dial := egressrelay.PolicyDialer(cd.dial, func() bool { return true }, egressRelayOwnAddr)
	for _, target := range []string{"10.23.0.6:443", "8.8.8.8:443"} {
		if conn, err := dial(context.Background(), "tcp", target); err == nil {
			conn.Close()
			t.Fatalf("%s admitted without an interface list", target)
		}
	}
	// Loopback needs no listing, so it is still refused with the right reason.
	if _, err := dial(context.Background(), "tcp", "127.0.0.1:9222"); !errors.Is(err, egressrelay.ErrOwnAddress) {
		t.Fatalf("loopback: error = %v", err)
	}
	if cd.calls.Load() != 0 {
		t.Fatalf("dialler was called %d times", cd.calls.Load())
	}
}

// socksConnectReply performs a no-auth SOCKS5 CONNECT to ip:port and returns the
// reply code.
func socksConnectReply(t *testing.T, relayAddr string, ip net.IP, port int) byte {
	t.Helper()
	conn, err := net.DialTimeout("tcp", relayAddr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	conn.Write([]byte{5, 1, 0})
	greet := make([]byte, 2)
	if _, err := io.ReadFull(conn, greet); err != nil {
		t.Fatalf("greeting: %v", err)
	}
	req := []byte{5, 1, 0, 1}
	req = append(req, ip.To4()...)
	req = append(req, byte(port>>8), byte(port))
	conn.Write(req)
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("reply: %v", err)
	}
	return reply[1]
}

// TestStartEgressRelayListenerRefusesLoopbackPortWithAllowLAN drives the
// production relay start through its seams: a real SOCKS listener, the real
// PolicyDialer and the real guard wiring, with allow_lan on. A loopback listener
// on an arbitrary ephemeral port stands in for a co-browse debug port or a
// mesh-chat lane: nothing lists it, and the relay still must not reach it.
func TestStartEgressRelayListenerRefusesLoopbackPortWithAllowLAN(t *testing.T) {
	ownRelayFixture(t)
	t.Setenv("CITADEL_EGRESS_ALLOW_LAN", "1")

	var accepts atomic.Int32
	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { target.Close() })
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			accepts.Add(1)
			c.Close()
		}
	}()
	targetPort := target.Addr().(*net.TCPAddr).Port

	relayLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	swapRelaySeams(t, true, func(string, string) (net.Listener, string, error) { return relayLn, "100.64.0.9", nil })
	origResolver := egressRelayResolver
	egressRelayResolver = &egressrelay.MockIdentityResolver{Identity: &egressrelay.PeerIdentity{LoginName: "peer", SameOwner: true}}
	t.Cleanup(func() { egressRelayResolver = origResolver })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := startEgressRelayListener(ctx); err != nil {
		t.Fatal(err)
	}

	if got := socksConnectReply(t, relayLn.Addr().String(), net.ParseIP("127.0.0.1"), targetPort); got == 0 {
		t.Fatal("CONNECT to an unlisted loopback port succeeded with allow_lan on")
	}
	// The co-browse debug port too, listening or not.
	if got := socksConnectReply(t, relayLn.Addr().String(), net.ParseIP("127.0.0.1"), 9222); got == 0 {
		t.Fatal("CONNECT to loopback 9222 succeeded with allow_lan on")
	}
	time.Sleep(100 * time.Millisecond)
	if accepts.Load() != 0 {
		t.Fatalf("loopback listener accepted %d connections through the relay", accepts.Load())
	}
}
