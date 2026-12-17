// internal/network/backend_test.go
// Exercises NetworkServer against a fake Backend. Before the Backend split
// (issue #643) none of these paths were reachable without a live tsnet server
// and a real coordination server, so they had no unit coverage at all.
package network

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"

	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// fakeBackend is a Backend whose every answer is set by the test.
type fakeBackend struct {
	status    *ipnstate.Status
	statusErr error
	statusFn  func(context.Context) (*ipnstate.Status, error)
	ip4, ip6  netip.Addr
	ping      *ipnstate.PingResult
	pingErr   error

	whois    *apitype.WhoIsResponse
	whoisErr error

	closed      bool
	redialed    int
	redialErr   error
	reauthedKey string
	reauthErr   error
}

func (f *fakeBackend) Up(context.Context) error { return nil }

func (f *fakeBackend) Close() error {
	f.closed = true
	return nil
}

func (f *fakeBackend) Status(ctx context.Context) (*ipnstate.Status, error) {
	if f.statusFn != nil {
		return f.statusFn(ctx)
	}
	return f.status, f.statusErr
}

func TestGetIPsContextBoundsStatus(t *testing.T) {
	for _, mode := range []BackendMode{ModeAttached, ModeTUN} {
		t.Run(string(mode), func(t *testing.T) {
			backend := &fakeBackend{statusFn: func(ctx context.Context) (*ipnstate.Status, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}}
			server := &NetworkServer{backend: backend, mode: mode}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			started := time.Now()
			if _, err := server.GetIPsContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("blocked status error = %v, want deadline", err)
			}
			if time.Since(started) > time.Second {
				t.Errorf("blocked status exceeded deadline: %s", time.Since(started))
			}
			backend.statusFn = nil
			backend.status = &ipnstate.Status{Self: &ipnstate.PeerStatus{TailscaleIPs: []netip.Addr{
				netip.MustParseAddr("100.64.0.9"), netip.MustParseAddr("fd00::9"),
			}}}
			addrs, err := server.GetIPsContext(context.Background())
			if err != nil || len(addrs) != 2 || addrs[0].String() != "100.64.0.9" || addrs[1].String() != "fd00::9" {
				t.Errorf("healthy status addresses = %v, error = %v", addrs, err)
			}
		})
	}
}

func (f *fakeBackend) TailscaleIPs() (netip.Addr, netip.Addr) { return f.ip4, f.ip6 }

func (f *fakeBackend) Dial(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeBackend) Listen(string, string) (net.Listener, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeBackend) ListenTLS(string, string) (net.Listener, error) {
	return nil, errors.New("not implemented")
}

func (f *fakeBackend) Ping(context.Context, netip.Addr, tailcfg.PingType) (*ipnstate.PingResult, error) {
	return f.ping, f.pingErr
}

func (f *fakeBackend) WhoIs(context.Context, string) (*apitype.WhoIsResponse, error) {
	if f.whois == nil && f.whoisErr == nil {
		return nil, errors.New("not implemented")
	}
	return f.whois, f.whoisErr
}

func (f *fakeBackend) Redial(context.Context) error {
	f.redialed++
	return f.redialErr
}

func (f *fakeBackend) Reauth(_ context.Context, authKey string) error {
	f.reauthedKey = authKey
	return f.reauthErr
}

// Compile-time proof that both implementations satisfy the contract. If a
// future TUN backend drifts, this fails at build time rather than at runtime
// on a node.
var (
	_ Backend = (*fakeBackend)(nil)
	_ Backend = (*userspaceBackend)(nil)
	_ Backend = (*tunBackend)(nil)
	_ Backend = (*attachedBackend)(nil)
)

// The authkey is the one field a status/reconnect check can never exercise:
// both VerifyOrReconnect and EnsureConnected call Connect(ctx, ""), so a node
// that reconnects from saved state goes green whether or not the key is
// plumbed through. Drop it and only `citadel login`, `citadel init --authkey`
// and ReconnectWithAuthKey break — silently. Pin the construction instead.
func TestUserspaceBackendCarriesConfig(t *testing.T) {
	b := newUserspaceBackend(ServerConfig{
		Hostname:   "node-1",
		ControlURL: "https://nexus.example",
	}, "/tmp/citadel-state", "hskey-abc")

	if got := b.srv.AuthKey; got != "hskey-abc" {
		t.Errorf("AuthKey = %q, want hskey-abc", got)
	}
	if got := b.srv.Dir; got != "/tmp/citadel-state" {
		t.Errorf("Dir = %q, want /tmp/citadel-state", got)
	}
	if got := b.srv.Hostname; got != "node-1" {
		t.Errorf("Hostname = %q, want node-1", got)
	}
	if got := b.srv.ControlURL; got != "https://nexus.example" {
		t.Errorf("ControlURL = %q, want https://nexus.example", got)
	}
	// Citadel nodes are persistent: an ephemeral node is removed from the
	// coordination server on disconnect and comes back with a new identity.
	if b.srv.Ephemeral {
		t.Error("Ephemeral = true, want false")
	}
}

// Interactive login passes no authkey and relies on the device auth flow.
// An empty string must stay empty rather than becoming a sentinel.
func TestUserspaceBackendEmptyAuthKey(t *testing.T) {
	b := newUserspaceBackend(ServerConfig{Hostname: "node-1"}, "/tmp/citadel-state", "")
	if b.srv.AuthKey != "" {
		t.Errorf("AuthKey = %q, want empty", b.srv.AuthKey)
	}
}

func serverWith(b Backend) *NetworkServer {
	return &NetworkServer{backend: b, connected: true, controlURL: "https://nexus.example"}
}

func TestIsConnectedTracksBackendState(t *testing.T) {
	tests := []struct {
		name    string
		backend *fakeBackend
		want    bool
	}{
		{"running", &fakeBackend{status: &ipnstate.Status{BackendState: "Running"}}, true},
		{"needs login", &fakeBackend{status: &ipnstate.Status{BackendState: "NeedsLogin"}}, false},
		{"stopped", &fakeBackend{status: &ipnstate.Status{BackendState: "Stopped"}}, false},
		// A backend that cannot answer is not connected — never assume up.
		{"status error", &fakeBackend{statusErr: errors.New("boom")}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := serverWith(tt.backend).IsConnected(); got != tt.want {
				t.Errorf("IsConnected() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestIsConnectedFalseWithoutBackend(t *testing.T) {
	s := &NetworkServer{}
	if s.IsConnected() {
		t.Error("IsConnected() = true with no backend, want false")
	}
}

func TestGetIPv4(t *testing.T) {
	s := serverWith(&fakeBackend{ip4: netip.MustParseAddr("100.64.0.7")})
	got, err := s.GetIPv4()
	if err != nil {
		t.Fatalf("GetIPv4() error = %v", err)
	}
	if got != "100.64.0.7" {
		t.Errorf("GetIPv4() = %q, want 100.64.0.7", got)
	}

	// No netmap yet: an unassigned address is an error, not an empty string a
	// caller might print as if it were real.
	if _, err := serverWith(&fakeBackend{}).GetIPv4(); err == nil {
		t.Error("GetIPv4() with no assigned address: want error, got nil")
	}
}

func TestStatusSummarizesBackend(t *testing.T) {
	s := serverWith(&fakeBackend{
		ip4: netip.MustParseAddr("100.64.0.7"),
		status: &ipnstate.Status{
			BackendState: "Running",
			Self: &ipnstate.PeerStatus{
				ID:      tailcfg.StableNodeID("1234"),
				DNSName: "mac-example-fixture1.tailnet.ts.net.",
			},
		},
	})

	got, err := s.Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if !got.Connected {
		t.Error("Connected = false, want true")
	}
	// The registered name wins over the requested hostname, and only the
	// first DNS label is kept.
	if got.Hostname != "mac-example-fixture1" {
		t.Errorf("Hostname = %q, want mac-example-fixture1", got.Hostname)
	}
	if got.NodeID != "1234" {
		t.Errorf("NodeID = %q, want 1234", got.NodeID)
	}
	if got.IPv4 != "100.64.0.7" {
		t.Errorf("IPv4 = %q, want 100.64.0.7", got.IPv4)
	}
}

func TestStatusWithoutBackendReportsDisconnected(t *testing.T) {
	got, err := (&NetworkServer{}).Status(context.Background())
	if err != nil {
		t.Fatalf("Status() error = %v", err)
	}
	if got.Connected {
		t.Error("Connected = true with no backend, want false")
	}
}

func TestGetPeersFiltersToSameUser(t *testing.T) {
	const selfUser = tailcfg.UserID(42)
	mine := key.NewNode().Public()
	theirs := key.NewNode().Public()

	s := serverWith(&fakeBackend{status: &ipnstate.Status{
		Self: &ipnstate.PeerStatus{UserID: selfUser},
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			mine: {
				HostName:     "linux-example",
				UserID:       selfUser,
				Online:       true,
				TailscaleIPs: []netip.Addr{netip.MustParseAddr("100.64.0.5")},
			},
			theirs: {
				HostName: "someone-elses-node",
				UserID:   tailcfg.UserID(99),
				Online:   true,
			},
		},
	}})

	peers, err := s.GetPeers(context.Background())
	if err != nil {
		t.Fatalf("GetPeers() error = %v", err)
	}
	if len(peers) != 1 {
		t.Fatalf("got %d peers, want 1 (other users must be filtered out)", len(peers))
	}
	if peers[0].Hostname != "linux-example" {
		t.Errorf("peer = %q, want linux-example", peers[0].Hostname)
	}
	if peers[0].IP != "100.64.0.5" {
		t.Errorf("peer IP = %q, want 100.64.0.5", peers[0].IP)
	}
}

// A self with no UserID (netmap not yet populated) must not silently hide
// every peer — GetPeers falls back to showing all of them.
func TestGetPeersFallsBackWhenSelfUnknown(t *testing.T) {
	s := serverWith(&fakeBackend{status: &ipnstate.Status{
		Peer: map[key.NodePublic]*ipnstate.PeerStatus{
			key.NewNode().Public(): {HostName: "a", UserID: tailcfg.UserID(1)},
			key.NewNode().Public(): {HostName: "b", UserID: tailcfg.UserID(2)},
		},
	}})

	peers, err := s.GetPeers(context.Background())
	if err != nil {
		t.Fatalf("GetPeers() error = %v", err)
	}
	if len(peers) != 2 {
		t.Errorf("got %d peers, want 2", len(peers))
	}
}

func TestPingPeerClassifiesPath(t *testing.T) {
	tests := []struct {
		name         string
		result       *ipnstate.PingResult
		wantConnType string
		wantRelay    string
	}{
		{
			name:         "derp relayed",
			result:       &ipnstate.PingResult{LatencySeconds: 0.025, DERPRegionCode: "sea"},
			wantConnType: "relay",
			wantRelay:    "sea",
		},
		{
			name:         "direct",
			result:       &ipnstate.PingResult{LatencySeconds: 0.004, Endpoint: "1.2.3.4:41641"},
			wantConnType: "direct",
		},
		{
			// Neither field set: report latency but claim nothing about the
			// path rather than guessing "direct".
			name:         "unknown path",
			result:       &ipnstate.PingResult{LatencySeconds: 0.01},
			wantConnType: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := serverWith(&fakeBackend{ping: tt.result})
			latency, connType, relay, err := s.PingPeer(context.Background(), "100.64.0.9")
			if err != nil {
				t.Fatalf("PingPeer() error = %v", err)
			}
			if want := tt.result.LatencySeconds * 1000; latency != want {
				t.Errorf("latency = %v, want %v", latency, want)
			}
			if connType != tt.wantConnType {
				t.Errorf("connType = %q, want %q", connType, tt.wantConnType)
			}
			if relay != tt.wantRelay {
				t.Errorf("relay = %q, want %q", relay, tt.wantRelay)
			}
		})
	}
}

func TestPingPeerRejectsMalformedAddress(t *testing.T) {
	s := serverWith(&fakeBackend{ping: &ipnstate.PingResult{}})
	if _, _, _, err := s.PingPeer(context.Background(), "not-an-ip"); err == nil {
		t.Error("PingPeer(\"not-an-ip\"): want error, got nil")
	}
}

func TestReauthPassesKeyToBackend(t *testing.T) {
	fake := &fakeBackend{}
	if err := serverWith(fake).Reauth(context.Background(), "hskey-fresh"); err != nil {
		t.Fatalf("Reauth() error = %v", err)
	}
	if fake.reauthedKey != "hskey-fresh" {
		t.Errorf("backend received key %q, want hskey-fresh", fake.reauthedKey)
	}
}

func TestReauthWithoutBackendErrors(t *testing.T) {
	if err := (&NetworkServer{}).Reauth(context.Background(), "hskey-fresh"); err == nil {
		t.Error("Reauth() with no backend: want error, got nil")
	}
}

func TestDisconnectClosesBackend(t *testing.T) {
	fake := &fakeBackend{}
	s := serverWith(fake)
	if err := s.Disconnect(); err != nil {
		t.Fatalf("Disconnect() error = %v", err)
	}
	if !fake.closed {
		t.Error("backend was not closed")
	}
	if s.backend != nil {
		t.Error("backend reference survived Disconnect")
	}
}

func TestRedial(t *testing.T) {
	fake := &fakeBackend{}
	server := serverWith(fake)
	if err := server.Redial(context.Background()); err != nil {
		t.Fatalf("Redial: %v", err)
	}
	if fake.redialed != 1 {
		t.Fatalf("backend redials = %d, want 1", fake.redialed)
	}

	fake.redialErr = errors.New("fixture control unavailable")
	if err := server.Redial(context.Background()); !errors.Is(err, fake.redialErr) {
		t.Fatalf("Redial error = %v, want fixture error", err)
	}

	if err := (&NetworkServer{}).Redial(context.Background()); err == nil {
		t.Fatal("Redial without a backend succeeded")
	}
}

// blockingStartBackend lets a test hold Redial inside the backend's Start.
type blockingStartBackend struct {
	*fakeBackend
	redialEntered chan struct{}
	releaseRedial chan struct{}
	reauthEntered chan struct{}
}

func (b *blockingStartBackend) Redial(context.Context) error {
	close(b.redialEntered)
	<-b.releaseRedial
	return nil
}

func (b *blockingStartBackend) Reauth(context.Context, string) error {
	close(b.reauthEntered)
	return nil
}

// Redial and Reauth both end in the backend's Start, and concurrent Start
// calls race. A Reauth (for example from the key renewer) must wait for an
// in-flight Redial to finish.
func TestRedialAndReauthAreSerialized(t *testing.T) {
	b := &blockingStartBackend{
		fakeBackend:   &fakeBackend{},
		redialEntered: make(chan struct{}),
		releaseRedial: make(chan struct{}),
		reauthEntered: make(chan struct{}),
	}
	server := serverWith(b)

	redialDone := make(chan error, 1)
	go func() { redialDone <- server.Redial(context.Background()) }()
	<-b.redialEntered

	reauthDone := make(chan error, 1)
	go func() { reauthDone <- server.Reauth(context.Background(), "hskey-fresh") }()

	select {
	case <-b.reauthEntered:
		t.Fatal("Reauth reached the backend while Redial was still in Start")
	case <-time.After(200 * time.Millisecond):
	}

	close(b.releaseRedial)
	select {
	case <-b.reauthEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("Reauth never ran after Redial finished")
	}
	if err := <-redialDone; err != nil {
		t.Fatalf("Redial: %v", err)
	}
	if err := <-reauthDone; err != nil {
		t.Fatalf("Reauth: %v", err)
	}
}

// A Redial right after Reauth would restart the control client and discard the
// authkey login that may still be in flight (Reauth returns before the login
// settles). The healer's Try variant must respect the same window.
func TestRedialAfterReauthDoesNotDiscardLogin(t *testing.T) {
	b := &fakeBackend{}
	server := serverWith(b)
	if err := server.Reauth(context.Background(), "hskey-fresh"); err != nil {
		t.Fatalf("Reauth: %v", err)
	}
	if err := server.Redial(context.Background()); !errors.Is(err, errMeshReauthPending) {
		t.Fatalf("Redial after Reauth = %v, want errMeshReauthPending", err)
	}
	if b.redialed != 0 {
		t.Fatalf("Redial reached the backend during authkey login grace: %d", b.redialed)
	}
	if _, err := server.TryRedial(context.Background()); !errors.Is(err, errMeshReauthPending) {
		t.Fatalf("TryRedial after Reauth = %v, want errMeshReauthPending", err)
	}
	if b.redialed != 0 {
		t.Fatalf("TryRedial reached the backend during authkey login grace: %d", b.redialed)
	}
}

// The window is tied to the clock, not just the next call: once the login has
// had time to settle a Redial is allowed through again.
func TestRedialAllowedAfterReauthWindow(t *testing.T) {
	b := &fakeBackend{}
	server := serverWith(b)
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	server.now = func() time.Time { return now }
	if err := server.Reauth(context.Background(), "hskey-fresh"); err != nil {
		t.Fatalf("Reauth: %v", err)
	}
	now = now.Add(meshHealReauthGrace + time.Second)
	if err := server.Redial(context.Background()); err != nil {
		t.Fatalf("Redial after grace: %v", err)
	}
	if b.redialed != 1 {
		t.Fatalf("backend redials after grace = %d, want 1", b.redialed)
	}
}

// TryReauth (the healer's path) opens the same window as Reauth.
func TestTryReauthDefersRedial(t *testing.T) {
	b := &fakeBackend{}
	server := serverWith(b)
	if _, err := server.TryReauth(context.Background(), "hskey-fresh"); err != nil {
		t.Fatalf("TryReauth: %v", err)
	}
	if _, err := server.TryRedial(context.Background()); !errors.Is(err, errMeshReauthPending) {
		t.Fatalf("TryRedial after TryReauth = %v, want errMeshReauthPending", err)
	}
	if b.redialed != 0 {
		t.Fatalf("TryRedial reached the backend during authkey login grace: %d", b.redialed)
	}
}

// blockingReauthBackend holds TryReauth inside the backend's Start so a Redial
// can queue on startMu before the login completes.
type blockingReauthBackend struct {
	*fakeBackend
	reauthEntered chan struct{}
	releaseReauth chan struct{}
}

func (b *blockingReauthBackend) Reauth(context.Context, string) error {
	close(b.reauthEntered)
	<-b.releaseReauth
	return nil
}

// A Redial already waiting on startMu when TryReauth's Start returns must see
// the login window. If the window is written only after the start lock is
// released, the waiting Redial slips in and discards the login.
func TestTryReauthWindowSetBeforeStartLockReleased(t *testing.T) {
	b := &blockingReauthBackend{
		fakeBackend:   &fakeBackend{},
		reauthEntered: make(chan struct{}),
		releaseReauth: make(chan struct{}),
	}
	server := serverWith(b)

	reauthDone := make(chan error, 1)
	go func() {
		_, err := server.TryReauth(context.Background(), "hskey-fresh")
		reauthDone <- err
	}()
	<-b.reauthEntered

	redialDone := make(chan error, 1)
	go func() { redialDone <- server.Redial(context.Background()) }()

	close(b.releaseReauth)
	if err := <-reauthDone; err != nil {
		t.Fatalf("TryReauth: %v", err)
	}
	select {
	case err := <-redialDone:
		if !errors.Is(err, errMeshReauthPending) {
			t.Fatalf("Redial after TryReauth = %v, want errMeshReauthPending", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting Redial did not return")
	}
	if b.redialed != 0 {
		t.Fatalf("Redial reached the backend during authkey login grace: %d", b.redialed)
	}
}

// Disconnect must not wait for an in-flight Start: the state lock is not held
// across Redial/Reauth, so a hung TUN Start cannot stall shutdown or later
// readers.
func TestDisconnectDoesNotWaitForInFlightRedial(t *testing.T) {
	b := &blockingStartBackend{
		fakeBackend:   &fakeBackend{},
		redialEntered: make(chan struct{}),
		releaseRedial: make(chan struct{}),
		reauthEntered: make(chan struct{}),
	}
	server := serverWith(b)
	defer close(b.releaseRedial)

	redialDone := make(chan error, 1)
	go func() { redialDone <- server.Redial(context.Background()) }()
	<-b.redialEntered

	disconnected := make(chan error, 1)
	go func() { disconnected <- server.Disconnect() }()
	select {
	case err := <-disconnected:
		if err != nil {
			t.Fatalf("Disconnect: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Disconnect blocked behind an in-flight backend Start")
	}
}

// The healer's Try variants refuse rather than queue behind an in-flight Start.
func TestTryRedialRefusesWhileStartInFlight(t *testing.T) {
	b := &blockingStartBackend{
		fakeBackend:   &fakeBackend{},
		redialEntered: make(chan struct{}),
		releaseRedial: make(chan struct{}),
		reauthEntered: make(chan struct{}),
	}
	server := serverWith(b)
	defer close(b.releaseRedial)

	redialDone := make(chan error, 1)
	go func() { redialDone <- server.Redial(context.Background()) }()
	<-b.redialEntered

	if _, err := server.TryRedial(context.Background()); !errors.Is(err, errMeshStartBusy) {
		t.Fatalf("TryRedial during Start = %v, want errMeshStartBusy", err)
	}
}

// A backend Start that ignores cancellation must not make the caller (the
// healer tick) unbounded: Try returns when its context ends.
func TestTryRedialHonorsContextWhenStartIgnoresIt(t *testing.T) {
	b := &blockingStartBackend{
		fakeBackend:   &fakeBackend{},
		redialEntered: make(chan struct{}),
		releaseRedial: make(chan struct{}),
		reauthEntered: make(chan struct{}),
	}
	server := serverWith(b)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	launched, err := server.TryRedial(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("TryRedial error = %v, want context deadline", err)
	}
	if !launched {
		t.Fatal("TryRedial reported a Start that outlived the deadline as never launched")
	}

	// The abandoned Start still holds startMu, so a second try is refused
	// instead of stacking another Start.
	if _, err := server.TryRedial(context.Background()); !errors.Is(err, errMeshStartBusy) {
		t.Fatalf("second TryRedial = %v, want errMeshStartBusy", err)
	}

	close(b.releaseRedial)
	deadline := time.Now().Add(5 * time.Second)
	for !server.startMu.TryLock() {
		if time.Now().After(deadline) {
			t.Fatal("startMu never released after Start returned")
		}
		time.Sleep(10 * time.Millisecond)
	}
	server.startMu.Unlock()
}

// A context that is already done refuses before Start, so the healer can tell
// a pre-launch timeout (no attempt) from a launched Start that timed out.
func TestTryRedialExpiredContextIsNotLaunched(t *testing.T) {
	b := &fakeBackend{}
	server := serverWith(b)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	launched, err := server.TryRedial(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("TryRedial error = %v, want context canceled", err)
	}
	if launched {
		t.Fatal("TryRedial with a done context reported a launched Start")
	}
	if b.redialed != 0 {
		t.Fatalf("TryRedial with a done context reached the backend: %d", b.redialed)
	}
}
