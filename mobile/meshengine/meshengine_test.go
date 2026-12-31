package meshengine

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"reflect"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/tailscale/wireguard-go/tun"
	"tailscale.com/control/controlclient"
	"tailscale.com/health"
	"tailscale.com/ipn"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/tailcfg"
	"tailscale.com/tsconst"
	"tailscale.com/types/key"
	"tailscale.com/wgengine"
	"tailscale.com/wgengine/router"
	"tailscale.com/wgengine/wgcfg"
)

func testConfig(t *testing.T) *Config {
	t.Helper()
	c, err := NewConfig("https://control.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"100.64.0.2", "fd7a:115c:a1e0::2"} {
		if err := c.ApprovePeer(a, 8443); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

type callbacks struct {
	mu             sync.Mutex
	states         []string
	locals, routes string
	routeError     error
}

func (c *callbacks) OnState(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.states = append(c.states, s)
}
func (c *callbacks) SetRoutes(l, r string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.locals, c.routes = l, r
	return c.routeError
}

type fakeCore struct {
	engine *Engine
	key    string
	err    error
	closed bool
}

func (c *fakeCore) start(k string) error { c.key = k; return c.err }
func (c *fakeCore) close()               { c.key = ""; c.closed = true }

func requireMobileBuild(t *testing.T) {
	t.Helper()
	if !safeBuild() {
		t.Skip("requires documented mobile build tags")
	}
}

func tcp(src, dst string, sport, dport uint16, flags byte) []byte {
	s, d := netip.MustParseAddr(src), netip.MustParseAddr(dst)
	off := 20
	if s.Is6() {
		off = 40
	}
	b := make([]byte, off+20)
	if off == 20 {
		b[0], b[9] = 0x45, 6
		binary.BigEndian.PutUint16(b[2:4], uint16(len(b)))
		a, z := s.As4(), d.As4()
		copy(b[12:16], a[:])
		copy(b[16:20], z[:])
	} else {
		b[0], b[6] = 0x60, 6
		binary.BigEndian.PutUint16(b[4:6], 20)
		a, z := s.As16(), d.As16()
		copy(b[8:24], a[:])
		copy(b[24:40], z[:])
	}
	binary.BigEndian.PutUint16(b[off:off+2], sport)
	binary.BigEndian.PutUint16(b[off+2:off+4], dport)
	b[off+12], b[off+13] = 5<<4, flags
	return b
}

func TestConfigScope(t *testing.T) {
	for _, u := range []string{"http://control.example", "https://user:secret@control.example", "https://control.example/path", "https://control.example?key=x"} {
		if _, err := NewConfig(u); err == nil {
			t.Fatalf("accepted %q", u)
		}
	}
	c := testConfig(t)
	for _, a := range []string{"0.0.0.0/0", "100.64.0.0/24", "192.0.2.1", "::ffff:100.64.0.2", "fe80::1%en0"} {
		if err := c.ApprovePeer(a, 8443); err == nil {
			t.Fatalf("accepted %q", a)
		}
	}
	for _, port := range []int{-1, 0, 65536} {
		if c.ApprovePeer("100.64.0.3", port) == nil {
			t.Fatal("accepted invalid port")
		}
	}
	for i := 3; i < MaxPeers+1; i++ {
		a := netip.AddrFrom4([4]byte{100, 64, 0, byte(i)})
		if err := c.ApprovePeer(a.String(), 8443); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ApprovePeer("100.64.1.1", 8443); err == nil {
		t.Fatal("peer limit not enforced")
	}
	e, err := New(c, new(callbacks))
	if err != nil {
		t.Fatal(err)
	}
	c.ApprovePeer("100.64.0.2", 9999)
	if e.policy.peers[netip.MustParseAddr("100.64.0.2")] != 8443 {
		t.Fatal("approval snapshot mutated")
	}
}

func TestPacketPolicy(t *testing.T) {
	c := testConfig(t)
	p := newPolicy(c.peers)
	for _, pair := range [][2]string{{"100.64.0.1", "100.64.0.2"}, {"fd7a:115c:a1e0::1", "fd7a:115c:a1e0::2"}} {
		local, peer := pair[0], pair[1]
		reply := tcp(peer, local, 8443, 50000, 0x12)
		if p.allow(reply, false) {
			t.Fatal("unsolicited reply accepted")
		}
		if !p.allow(tcp(local, peer, 50000, 8443, 2), true) {
			t.Fatal("approved SYN rejected")
		}
		if !p.allow(reply, false) {
			t.Fatal("approved response rejected")
		}
		if p.allow(tcp(peer, local, 8443, 50000, 2), false) {
			t.Fatal("inbound SYN accepted")
		}
		if p.allow(tcp(local, peer, 50000, 22, 2), true) {
			t.Fatal("unapproved port accepted")
		}
		if p.allow(tcp(peer, local, 8443, 50001, 16), false) {
			t.Fatal("wrong flow accepted")
		}
	}
	if p.allow(tcp("100.64.0.1", "100.64.0.3", 50000, 8443, 2), true) {
		t.Fatal("unapproved peer accepted")
	}
	good := tcp("100.64.0.1", "100.64.0.2", 50000, 8443, 2)
	for _, mutate := range []func([]byte){
		func(b []byte) { b[9] = 17 }, func(b []byte) { b[6] = 0x20 }, func(b []byte) { b[7] = 1 },
		func(b []byte) { b[3]-- }, func(b []byte) { b[0] = 0x44 }, func(b []byte) { b[32] = 0x40 },
	} {
		b := append([]byte(nil), good...)
		mutate(b)
		if p.allow(b, true) {
			t.Fatal("malformed/non-TCP packet accepted")
		}
	}
	v6 := tcp("fd7a:115c:a1e0::1", "fd7a:115c:a1e0::2", 50000, 8443, 2)
	v6[6] = 44
	if p.allow(v6, true) {
		t.Fatal("IPv6 fragment accepted")
	}
	for i := 0; i < len(good); i++ {
		if p.allow(good[:i], true) {
			t.Fatalf("truncated packet %d accepted", i)
		}
	}
	for i := 0; i < maxFlows+2; i++ {
		p.allow(tcp("100.64.0.1", "100.64.0.2", uint16(1000+i), 8443, 2), true)
	}
	if len(p.flows) > maxFlows {
		t.Fatal("flow map grew beyond limit")
	}
}

func TestTUNBoundsAndShutdown(t *testing.T) {
	dev := newTUN()
	if 2*unsafe.Sizeof(packetQueue{}) > BufferLimit {
		t.Fatal("packet rings exceed buffer budget")
	}
	for i := 0; i < QueueDepth; i++ {
		if err := dev.out.put([]byte{byte(i + 1)}, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := dev.out.put([]byte{1}, false); !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("full queue: %v", err)
	}
	slab := make([]byte, MTU+2*tun.ReadPacketSpacing)
	packets := make([]tun.ReadPacket, 1)
	for i := 0; i < QueueDepth; i++ {
		n, err := dev.Read(slab, packets)
		if err != nil || n != 1 || packets[0].Offset != tun.ReadPacketSpacing || slab[packets[0].Offset] != byte(i+1) {
			t.Fatalf("read %d: %d %v", i, n, err)
		}
	}
	original := []byte{1, 2, 3}
	if _, err := dev.Write([][]byte{original}, 0); err != nil {
		t.Fatal(err)
	}
	original[0] = 9
	if _, err := dev.in.get(make([]byte, 1)); !errors.Is(err, io.ErrShortBuffer) {
		t.Fatal(err)
	}
	b := make([]byte, MTU)
	n, err := dev.in.get(b)
	if err != nil || n != 3 || b[0] != 1 {
		t.Fatal("packet was not copied or short read lost it")
	}
	for i := 0; i < QueueDepth; i++ {
		dev.Write([][]byte{{1}}, 0)
	}
	blockedWrite := make(chan error, 1)
	go func() { _, err := dev.Write([][]byte{{1}}, 0); blockedWrite <- err }()
	blockedRead := make(chan error, 1)
	go func() { _, err := dev.Read(slab, packets); blockedRead <- err }()
	dev.Close()
	dev.Close()
	for _, ch := range []chan error{blockedRead, blockedWrite} {
		select {
		case err := <-ch:
			if !errors.Is(err, ErrClosed) {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("stop left I/O blocked")
		}
	}
	if dev.in.count != 0 || dev.out.count != 0 {
		t.Fatal("queues not drained")
	}
	if _, err := dev.Write([][]byte{{1}}, -1); !errors.Is(err, ErrPacket) {
		t.Fatal(err)
	}
	if err := dev.out.put(make([]byte, MTU+1), false); !errors.Is(err, ErrPacket) {
		t.Fatal(err)
	}
}

func TestRoutesOnlyApprovedHosts(t *testing.T) {
	cb := new(callbacks)
	e, _ := New(testConfig(t), cb)
	r := &platformRouter{owner: e}
	err := r.Set(&router.Config{
		LocalAddrs: []netip.Prefix{netip.MustParsePrefix("100.64.0.1/32"), netip.MustParsePrefix("192.0.2.0/24")},
		Routes:     []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48"), netip.MustParsePrefix("192.0.2.0/24")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if cb.locals != "100.64.0.1/32" || cb.routes != "100.64.0.2/32\nfd7a:115c:a1e0::2/128" {
		t.Fatalf("unexpected routes %q %q", cb.locals, cb.routes)
	}
	cb.routeError = errors.New("platform unavailable")
	if err := r.Set(&router.Config{}); err == nil || e.routesReady {
		t.Fatal("failed route update marked ready")
	}
	cb.routeError = nil
	r.Close()
	if cb.locals != "" || cb.routes != "" {
		t.Fatal("routes survived close")
	}
}

type captureEngine struct {
	wgengine.Engine
	lookup func(netip.Addr) (key.NodePublic, bool)
	peer   func(key.NodePublic) (wgcfg.PeerConfig, bool)
}

func (c *captureEngine) SetPeerByIPPacketFunc(fn func(netip.Addr) (key.NodePublic, bool)) {
	c.lookup = fn
}
func (c *captureEngine) SetPeerConfigFunc(fn func(key.NodePublic) (wgcfg.PeerConfig, bool)) {
	c.peer = fn
}
func TestWireGuardPeerFiltering(t *testing.T) {
	capture := new(captureEngine)
	e := &approvedEngine{Engine: capture, policy: newPolicy(testConfig(t).peers)}
	e.SetPeerByIPPacketFunc(func(netip.Addr) (key.NodePublic, bool) { return key.NodePublic{}, true })
	if _, ok := capture.lookup(netip.MustParseAddr("100.64.0.3")); ok {
		t.Fatal("unapproved lookup succeeded")
	}
	if _, ok := capture.lookup(netip.MustParseAddr("100.64.0.2")); !ok {
		t.Fatal("approved lookup failed")
	}
	for _, tt := range []struct {
		ips  []netip.Prefix
		want bool
	}{
		{[]netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")}, false},
		{[]netip.Prefix{netip.MustParsePrefix("100.64.0.3/32")}, false},
		{[]netip.Prefix{netip.MustParsePrefix("100.64.0.2/32"), netip.MustParsePrefix("0.0.0.0/0")}, true},
	} {
		e.SetPeerConfigFunc(func(key.NodePublic) (wgcfg.PeerConfig, bool) { return wgcfg.PeerConfig{AllowedIPs: tt.ips}, true })
		cfg, ok := capture.peer(key.NodePublic{})
		if ok != tt.want {
			t.Fatalf("peer accepted=%v want %v", ok, tt.want)
		}
		if ok && (len(cfg.AllowedIPs) != 1 || cfg.AllowedIPs[0].String() != "100.64.0.2/32") {
			t.Fatal("peer kept a broad route")
		}
	}
}

func TestLifecycle(t *testing.T) {
	requireMobileBuild(t)
	before := debug.SetMemoryLimit(-1)
	cb := new(callbacks)
	e, _ := New(testConfig(t), cb)
	defer e.Stop()
	f := &fakeCore{engine: e}
	e.factory = func(*Engine) (sessionCore, error) { return f, nil }
	if err := e.Start("test-join-secret"); err != nil {
		t.Fatal(err)
	}
	if e.State() != StateEnrolling || debug.SetMemoryLimit(-1) != MemoryLimit {
		t.Fatal("start state or memory limit")
	}
	if err := e.Start("another-key"); err == nil {
		t.Fatal("duplicate start")
	}
	state := ipn.Running
	e.notify(ipn.Notify{State: &state})
	if e.State() != StateNodeUnreachable {
		t.Fatal(e.State())
	}
	e.ReportReachable(true)
	if e.State() == StateConnected {
		t.Fatal("connected without routes")
	}
	r := &platformRouter{owner: e}
	r.Set(&router.Config{LocalAddrs: []netip.Prefix{netip.MustParsePrefix("100.64.0.1/32")}, Routes: []netip.Prefix{netip.MustParsePrefix("100.64.0.2/32")}})
	e.ReportReachable(true)
	if e.State() != StateConnected {
		t.Fatal(e.State())
	}
	e.ReportReachable(false)
	if e.State() != StateNodeUnreachable {
		t.Fatal(e.State())
	}
	state = ipn.Stopped
	e.notify(ipn.Notify{State: &state})
	if e.State() != StateOffline {
		t.Fatal(e.State())
	}
	e.Revoke()
	e.Stop()
	if e.State() != StateRevoked || !f.closed || f.key != "" || debug.SetMemoryLimit(-1) != before {
		t.Fatal("revocation did not release session")
	}
	if !reflect.DeepEqual(cb.states, []string{StateEnrolling, StateNodeUnreachable, StateConnected, StateNodeUnreachable, StateOffline, StateRevoked}) {
		t.Fatalf("callbacks: %v", cb.states)
	}
	if err := e.Start("key"); err == nil {
		t.Fatal("revoked session restarted")
	}
	if err := e.WritePacket([]byte{1}); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, err := e.ReadPacket(make([]byte, MTU)); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestStartFailureRedactsKey(t *testing.T) {
	requireMobileBuild(t)
	e, _ := New(testConfig(t), new(callbacks))
	defer e.Stop()
	f := &fakeCore{err: errors.New("test-secret")}
	e.factory = func(*Engine) (sessionCore, error) { return f, nil }
	err := e.Start("test-secret")
	if err == nil || strings.Contains(err.Error(), "test-secret") || !f.closed || e.State() != StateOffline {
		t.Fatal("start failure not cleaned and redacted")
	}
}

// Builds the real pinned LocalBackend and wgengine over the packet TUN. Replaces
// only the control client, avoiding enrollment or any external server in tests.
func TestRealCoreStartStop(t *testing.T) {
	requireMobileBuild(t)
	cb := new(callbacks)
	e, _ := New(testConfig(t), cb)
	defer e.Stop()
	e.factory = func(owner *Engine) (sessionCore, error) {
		s, err := newCore(owner)
		if err != nil {
			return nil, err
		}
		c := s.(*core)
		c.lb.ForTest().SetControlClientGetter(func(opts controlclient.Options) (controlclient.Client, error) {
			if opts.AuthKey != "test-memory-only-key" {
				t.Error("key not passed in memory")
			}
			return &controlStub{}, nil
		})
		return c, nil
	}
	if err := e.Start("test-memory-only-key"); err != nil {
		t.Fatal(err)
	}
	core := e.core.(*core)
	stateJSON, err := core.sys.StateStore.Get().(*mem.Store).ExportToJSON()
	if err != nil || strings.Contains(string(stateJSON), "test-memory-only-key") {
		t.Fatal("join key reached state store", err)
	}
	prefs := core.lb.Prefs()
	if prefs.CorpDNS() || prefs.RouteAll() || !prefs.ShieldsUp() || prefs.RunSSH() || prefs.ExitNodeID() != "" || prefs.AdvertiseRoutes().Len() != 0 {
		t.Fatal("unsafe backend preferences")
	}
	e.Stop()
	if cb.routes != "" || e.State() != StateOffline {
		t.Fatal("stop did not clear routes/state")
	}
}

type controlStub struct{}

func (*controlStub) Shutdown()                      {}
func (*controlStub) Login(controlclient.LoginFlags) {}
func (*controlStub) SetPaused(bool)                 {}
func (*controlStub) AuthCantContinue() bool         { return false }

func (*controlStub) Logout(context.Context) error       { return nil }
func (*controlStub) SetHostinfo(*tailcfg.Hostinfo)      {}
func (*controlStub) SetNetInfo(*tailcfg.NetInfo)        {}
func (*controlStub) SetTKAHead(string)                  {}
func (*controlStub) UpdateEndpoints([]tailcfg.Endpoint) {}
func (*controlStub) SetDiscoPublicKey(key.DiscoPublic)  {}
func (*controlStub) SetIPForwardingBroken(bool)         {}
func (*controlStub) ClientID() int64                    { return 1 }

func TestUnsafeBuildCannotStart(t *testing.T) {
	if safeBuild() {
		t.Skip("mobile features already omitted")
	}
	e, _ := New(testConfig(t), new(callbacks))
	if err := e.Start("test-secret"); err == nil || e.tun != nil {
		t.Fatal("unsafe build started a session")
	}
}

func TestHealthAndPacketAdmission(t *testing.T) {
	cb := new(callbacks)
	e, _ := New(testConfig(t), cb)
	e.tun = newTUN()
	defer e.Stop()
	state := ipn.Running
	e.notify(ipn.Notify{State: &state})
	packet := tcp("100.64.0.1", "100.64.0.2", 50000, 8443, 2)
	if err := e.WritePacket(packet); !errors.Is(err, ErrDenied) {
		t.Fatal("forwarded before routes", err)
	}
	r := &platformRouter{owner: e}
	cfg := &router.Config{LocalAddrs: []netip.Prefix{netip.MustParsePrefix("100.64.0.1/32")}, Routes: []netip.Prefix{netip.MustParsePrefix("100.64.0.2/32")}}
	if err := r.Set(cfg); err != nil {
		t.Fatal(err)
	}
	e.ReportReachable(true)
	if e.State() != StateConnected {
		t.Fatal(e.State())
	}
	for i := 0; i < QueueDepth; i++ {
		if err := e.WritePacket(packet); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.WritePacket(packet); !errors.Is(err, ErrWouldBlock) {
		t.Fatal("platform did not receive backpressure", err)
	}
	e.notify(ipn.Notify{Health: &health.State{Warnings: map[health.WarnableCode]health.UnhealthyState{tsconst.HealthWarnableNotInMapPoll: {}}}})
	if e.State() != StateOffline || e.canForward() {
		t.Fatal("control loss left traffic active")
	}
	e.ReportReachable(true)
	if e.State() != StateOffline {
		t.Fatal("stale probe bypassed offline state")
	}
	e.notify(ipn.Notify{Health: &health.State{}})
	if e.State() != StateNodeUnreachable {
		t.Fatal("recovery reused a stale probe")
	}
	e.ReportReachable(true)
	if e.State() != StateConnected {
		t.Fatal(e.State())
	}
	cb.routeError = errors.New("route failure")
	if err := r.Set(cfg); err == nil || e.canForward() {
		t.Fatal("route failure left forwarding active")
	}
	cb.routeError = nil
	r.Set(cfg)
	if e.State() == StateConnected {
		t.Fatal("route change reused stale probe")
	}
	e.notify(ipn.Notify{Health: &health.State{Warnings: map[health.WarnableCode]health.UnhealthyState{tsconst.HealthWarnableNodeRemoved: {}}}})
	if e.State() != StateRevoked || e.canForward() {
		t.Fatal("confirmed revocation left traffic active")
	}
	if err := e.WritePacket(packet); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}

func TestStopReportsRouteCleanupFailure(t *testing.T) {
	cb := &callbacks{routeError: errors.New("private diagnostic")}
	e, _ := New(testConfig(t), cb)
	e.tun = newTUN()
	err := e.Stop()
	if err == nil || strings.Contains(err.Error(), "private diagnostic") {
		t.Fatal("cleanup error lost or leaked details", err)
	}
	cb.routeError = nil
	if err := e.Stop(); err != nil {
		t.Fatal("cleanup retry failed", err)
	}
	cb.locals, cb.routes = "new session", "new routes"
	if err := e.Stop(); err != nil || cb.routes != "new routes" {
		t.Fatal("idempotent stop changed later settings", err)
	}
}
