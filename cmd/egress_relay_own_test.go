// cmd/egress_relay_own_test.go
//
// citadel #2262: the egress relay refuses this node's own service ports on this
// node's own addresses whatever allow_lan says. These tests drive the real
// composition (egressRelayOwnGuard over ownServerPort, the work flags, the
// gateway facts file and platformLocalAddress), with only the interface and mesh
// address listings and the gateway reference stubbed.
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
	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/services"
)

// ownRelayFixture installs an own-port set that is entirely hermetic: nothing
// here reads this machine's node state.
func ownRelayFixture(t *testing.T) {
	t.Helper()
	useCmdFixtureHome(t, t.TempDir())
	origState := provisionedStateDirOverride
	provisionedStateDirOverride = t.TempDir()
	origCmd, origTerm, origVNC, origEmb := ownServerCommand, workTerminalPort, workGatewayVNC, workGatewayEmbedding
	origStatus, origGW, origGWOn := workStatusPort, workGatewayPort, workGateway
	origAddrs, origMesh := platformInterfaceAddrs, platformMeshAddrs

	t.Setenv("CITADEL_CONTROL_PORT", "18444")
	setProvisionedServiceGateway(gateway.NewServer(gateway.Config{}), 19443, true, "", 18080)
	ownServerCommand = "work"
	workTerminalPort, workGatewayVNC, workGatewayEmbedding = 17860, 16080, 18102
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
	t.Cleanup(func() {
		setProvisionedServiceGateway(nil, 0, false, "", 0)
		provisionedStateDirOverride = origState
		ownServerCommand, workTerminalPort, workGatewayVNC, workGatewayEmbedding = origCmd, origTerm, origVNC, origEmb
		workStatusPort, workGatewayPort, workGateway = origStatus, origGW, origGWOn
		platformInterfaceAddrs, platformMeshAddrs = origAddrs, origMesh
	})
}

type countingDial struct{ calls atomic.Int32 }

func (c *countingDial) dial(context.Context, string, string) (net.Conn, error) {
	c.calls.Add(1)
	a, b := net.Pipe()
	b.Close()
	return a, nil
}

func TestEgressRelayOwnPortSources(t *testing.T) {
	ownRelayFixture(t)
	if err := writeGatewayFacts(gatewayFacts{Port: 9443, StatusPort: 9080, ControlPort: 9444, TerminalPort: 9860, VNCPort: 9081, EmbeddingPort: 9102}); err != nil {
		t.Fatal(err)
	}
	for name, port := range map[string]int{
		"live gateway":          19443,
		"live status":           18080,
		"control env":           18444,
		"terminal flag":         17860,
		"vnc flag":              16080,
		"embedding flag":        18102,
		"facts gateway":         9443,
		"facts status":          9080,
		"facts control":         9444,
		"facts terminal":        9860,
		"facts vnc":             9081,
		"facts embedding":       9102,
		"managed engine":        services.BonsaiHostPort,
		"reserved terminal":     services.TerminalPort,
		"reserved gateway":      services.GatewayHTTPSPort,
		"hosted-app pod range":  services.AppPodPortRangeStart,
		"local engine (ollama)": services.OllamaHostPort,
	} {
		if !egressRelayOwnPort(port) {
			t.Errorf("%s port %d is not treated as own", name, port)
		}
	}
	for _, port := range []int{0, 70000, 443, 22, 51234} {
		if egressRelayOwnPort(port) {
			t.Errorf("port %d must not be treated as own", port)
		}
	}
}

func TestEgressRelayGuardRefusesEveryOwnTargetInBothModes(t *testing.T) {
	ownRelayFixture(t)
	ports := []int{19443, 18080, 18444, 17860, 16080, 18102, services.BonsaiHostPort}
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
				dial := egressrelay.PolicyDialer(cd.dial, func() bool { return lan }, egressRelayOwnGuard())
				conn, err := dial(context.Background(), "tcp", target)
				if err == nil {
					conn.Close()
				}
				if err == nil || cd.calls.Load() != 0 {
					t.Errorf("allow_lan=%v target %s was reached (err=%v)", lan, target, err)
					continue
				}
				// With allow_lan on only the own-port guard can refuse these.
				if lan && !errors.Is(err, egressrelay.ErrOwnServiceTarget) {
					t.Errorf("allow_lan=true target %s: error = %v, want ErrOwnServiceTarget", target, err)
				}
			}
		}
	}
}

func TestEgressRelayGuardAllowsNonOwnTargetsWithAllowLAN(t *testing.T) {
	ownRelayFixture(t)
	for _, target := range []string{
		"10.23.0.6:18080",   // another LAN host on an own port number
		"[fd00::7]:19443",   // another mesh-range host
		"192.168.7.7:22",    // LAN host, ordinary port
		"127.0.0.1:51234",   // this node, not a service port
		"203.0.113.5:51234", // own address, not a service port
		"100.64.1.2:443",    // peer on the mesh
		"[::ffff:10.23.0.6]:18444",
	} {
		cd := &countingDial{}
		dial := egressrelay.PolicyDialer(cd.dial, func() bool { return true }, egressRelayOwnGuard())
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

func TestEgressRelayGuardFailsClosedWhenOwnAddressesUnknown(t *testing.T) {
	ownRelayFixture(t)
	platformInterfaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("interfaces unavailable") }
	cd := &countingDial{}
	dial := egressrelay.PolicyDialer(cd.dial, func() bool { return true }, egressRelayOwnGuard())
	if conn, err := dial(context.Background(), "tcp", "10.23.0.6:18080"); err == nil {
		conn.Close()
		t.Fatal("own-port target admitted without an interface list")
	}
	// Loopback needs no listing, so it is still refused with the right reason.
	if _, err := dial(context.Background(), "tcp", "127.0.0.1:18080"); !errors.Is(err, egressrelay.ErrOwnServiceTarget) {
		t.Fatalf("loopback own port: error = %v", err)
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

// TestStartEgressRelayListenerRefusesOwnPortWithAllowLAN drives the production
// relay start through its seams: a real SOCKS listener, the real PolicyDialer and
// the real guard wiring, with allow_lan on.
func TestStartEgressRelayListenerRefusesOwnPortWithAllowLAN(t *testing.T) {
	ownRelayFixture(t)
	t.Setenv("CITADEL_EGRESS_ALLOW_LAN", "1")

	var ownAccepts, otherAccepts atomic.Int32
	serve := func(counter *atomic.Int32) int {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				counter.Add(1)
				c.Close()
			}
		}()
		return ln.Addr().(*net.TCPAddr).Port
	}
	ownPort := serve(&ownAccepts)
	otherPort := serve(&otherAccepts)
	// The first listener stands in for the node's gateway, which is loopback-only.
	workTerminalPort = ownPort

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

	loop := net.ParseIP("127.0.0.1")
	if got := socksConnectReply(t, relayLn.Addr().String(), loop, ownPort); got == 0 {
		t.Fatal("CONNECT to the node's own loopback service port succeeded")
	}
	if got := socksConnectReply(t, relayLn.Addr().String(), loop, otherPort); got != 0 {
		t.Fatalf("CONNECT to a non-own loopback port with allow_lan on failed, reply %d", got)
	}
	time.Sleep(100 * time.Millisecond)
	if ownAccepts.Load() != 0 {
		t.Fatalf("own port accepted %d connections through the relay", ownAccepts.Load())
	}
	if otherAccepts.Load() != 1 {
		t.Fatalf("non-own port accepted %d connections, want 1", otherAccepts.Load())
	}
}
