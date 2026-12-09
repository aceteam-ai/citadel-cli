package status

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

const agentMeshIP = "100.64.0.42"

// agentSelfIPs is the node's own mesh address in the agent auth tests.
func agentSelfIPs() []netip.Addr { return []netip.Addr{netip.MustParseAddr(agentMeshIP)} }

// withLocalAddr pins the connection's local (destination) address, which is how
// a request proves it arrived on a mesh destination rather than a LAN one.
func withLocalAddr(r *http.Request, local string) *http.Request {
	la, err := net.ResolveTCPAddr("tcp", local)
	if err != nil {
		panic(err)
	}
	return r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(la)))
}

func allAgentProviders(calls *int) *AgentProviders {
	bump := func() { *calls++ }
	return &AgentProviders{
		WorkerStatus:  func() any { bump(); return map[string]any{} },
		NodeInfo:      func() any { bump(); return map[string]any{} },
		Doctor:        func() any { bump(); return map[string]any{} },
		Config:        func() any { bump(); return map[string]any{} },
		Logs:          func(LogQuery) (string, error) { bump(); return "x", nil },
		VendorAgents:  func(bool) (any, error) { bump(); return map[string]any{}, nil },
		Resubscribe:   func() (any, error) { bump(); return map[string]any{}, nil },
		WorkerRestart: func() (any, error) { bump(); return map[string]any{}, nil },
		SetLogLevel:   func(bool) any { bump(); return map[string]any{} },
	}
}

func serve(mux *http.ServeMux, r *http.Request) int {
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w.Code
}

var readOnlyAgentPaths = []string{"/agent/worker-status", "/agent/node-info", "/agent/doctor", "/agent/vendor-agents"}
var sensitiveAgentPaths = []string{"/agent/config", "/agent/logs", "/agent/set-log-level", "/agent/resubscribe", "/agent/worker-restart"}

func agentMethod(path string) string {
	switch path {
	case "/agent/set-log-level", "/agent/resubscribe", "/agent/worker-restart":
		return http.MethodPost
	}
	return http.MethodGet
}

// inReadOnly reports whether path is one of the read-only routes served behind
// the caller gate; the sensitive routes answer a fixed 403 before the gate runs.
func inReadOnly(path string) bool {
	for _, p := range readOnlyAgentPaths {
		if path == p {
			return true
		}
	}
	return false
}

// A CGNAT source the verifier does not vouch for is refused on every /agent/*
// route, and no provider runs.
func TestAgentRefusesUnverifiedMeshSource(t *testing.T) {
	var calls int
	_, mux := newAgentMux(allAgentProviders(&calls))
	for _, path := range append(append([]string{}, readOnlyAgentPaths...), sensitiveAgentPaths...) {
		r := vpnReq(agentMethod(path), path)
		r.RemoteAddr = "100.64.0.99:4000"
		if code := serve(mux, r); code != http.StatusForbidden {
			t.Errorf("%s: want 403 for unverified mesh source, got %d", path, code)
		}
	}
	if calls != 0 {
		t.Fatalf("providers ran %d time(s) for refused requests", calls)
	}
}

// With no verifier configured, mesh origin never admits anyone (fail closed).
func TestAgentNilVerifierFailsClosed(t *testing.T) {
	var calls int
	s := NewServer(ServerConfig{Port: 8080, Agent: allAgentProviders(&calls), SelfMeshIPs: agentSelfIPs}, NewCollector(CollectorConfig{NodeName: "n"}))
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	if code := serve(mux, vpnReq(http.MethodGet, "/agent/worker-status")); code != http.StatusForbidden {
		t.Fatalf("want 403, got %d", code)
	}
}

// A verifier-approved peer reaches the read-only routes but a sensitive route
// on the plaintext listener is a fixed 403 pointing at the control listener.
func TestAgentVerifiedPeerReadOnlyOnly(t *testing.T) {
	var calls int
	_, mux := newAgentMux(allAgentProviders(&calls))
	for _, path := range readOnlyAgentPaths {
		if code := serve(mux, vpnReq(http.MethodGet, path)); code != http.StatusOK {
			t.Errorf("%s: verified peer want 200, got %d", path, code)
		}
	}
	before := calls
	for _, path := range sensitiveAgentPaths {
		if code := serve(mux, vpnReq(agentMethod(path), path)); code != http.StatusForbidden {
			t.Errorf("%s: want 403 stub on plaintext listener, got %d", path, code)
		}
	}
	if calls != before {
		t.Fatalf("sensitive providers ran on the plaintext listener")
	}
}

// A verified source address does not survive a forwarding header.
func TestAgentForwardedRequestRefused(t *testing.T) {
	var calls int
	_, mux := newAgentMux(allAgentProviders(&calls))
	for _, remote := range []string{"100.64.0.5:1", "127.0.0.1:1"} {
		r := httptest.NewRequest(http.MethodGet, "/agent/worker-status", nil)
		r.RemoteAddr = remote
		if strings.HasPrefix(remote, "100.64.0.5:") {
			r = withLocalAddr(r, agentMeshIP+":8080")
		}
		r.Header.Set("X-Forwarded-For", "203.0.113.9")
		if code := serve(mux, r); code != http.StatusForbidden {
			t.Errorf("%s forwarded: want 403, got %d", remote, code)
		}
	}
}

// A verified peer is admitted only when the connection arrived on one of this
// node's mesh destinations. A LAN destination, an unknown set of self IPs, or a
// SelfMeshIPs func returning nil all fail closed, even for a vouched peer.
func TestAgentRequiresMeshDestination(t *testing.T) {
	cases := []struct {
		name     string
		self     func() []netip.Addr
		local    string
		wantCode int
	}{
		{"verified peer on mesh destination", agentSelfIPs, agentMeshIP + ":8080", http.StatusOK},
		{"verified peer on LAN destination", agentSelfIPs, "192.168.1.10:8080", http.StatusForbidden},
		{"no self IPs configured", nil, agentMeshIP + ":8080", http.StatusForbidden},
		{"self IPs func returns nil", func() []netip.Addr { return nil }, agentMeshIP + ":8080", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			s := NewServer(ServerConfig{Port: 8080, Agent: allAgentProviders(&calls), SelfMeshIPs: tc.self, PeerVerifier: testPeerVerifier}, NewCollector(CollectorConfig{NodeName: "n"}))
			mux := http.NewServeMux()
			s.registerAgentRoutes(mux)
			for _, path := range readOnlyAgentPaths {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.RemoteAddr = "100.64.0.5:4000"
				r = withLocalAddr(r, tc.local)
				if code := serve(mux, r); code != tc.wantCode {
					t.Errorf("%s: want %d, got %d", path, tc.wantCode, code)
				}
			}
			if tc.wantCode == http.StatusForbidden && calls != 0 {
				t.Fatalf("providers ran %d time(s) for a refused request", calls)
			}
			if tc.wantCode == http.StatusOK && calls != len(readOnlyAgentPaths) {
				t.Fatalf("providers ran %d time(s), want %d", calls, len(readOnlyAgentPaths))
			}
		})
	}
}

// Loopback is not an identity: every /agent/* route refuses it, including with
// a loopback Host, a non-loopback Host, an Origin header, or IPv6 loopback.
func TestAgentLoopbackRefused(t *testing.T) {
	var calls int
	_, mux := newAgentMux(allAgentProviders(&calls))
	for _, path := range append(append([]string{}, readOnlyAgentPaths...), sensitiveAgentPaths...) {
		for name, mod := range map[string]func(*http.Request){
			"plain":        func(*http.Request) {},
			"loopbackHost": func(r *http.Request) { r.Host = "127.0.0.1:8080" },
			"rebindHost":   func(r *http.Request) { r.Host = "attacker.example:8080" },
			"origin":       func(r *http.Request) { r.Header.Set("Origin", "http://attacker.example") },
			"ipv6":         func(r *http.Request) { r.RemoteAddr = "[::1]:5" },
		} {
			r := loopbackReq(agentMethod(path), path)
			mod(r)
			if code := serve(mux, r); code != http.StatusForbidden {
				t.Errorf("%s (%s): loopback want 403, got %d", path, name, code)
			}
		}
	}
	if calls != 0 {
		t.Fatalf("providers ran %d time(s) for loopback requests", calls)
	}
}

// A LAN source is refused everywhere.
func TestAgentLANRefused(t *testing.T) {
	var calls int
	_, mux := newAgentMux(allAgentProviders(&calls))
	for _, path := range append(append([]string{}, readOnlyAgentPaths...), sensitiveAgentPaths...) {
		r := httptest.NewRequest(agentMethod(path), path, nil)
		r.RemoteAddr = "192.168.1.50:1234"
		if code := serve(mux, r); code != http.StatusForbidden {
			t.Errorf("%s: LAN want 403, got %d", path, code)
		}
	}
}

// A verifier that vouches for ANY caller is not enough: the gate must still
// require a mesh source, and therefore the isVPNOrigin check is load-bearing.
// A LAN source arriving on the node's own mesh destination is refused on
// every route, and the verifier never runs (a permissive verifier would
// otherwise admit the LAN caller).
func TestAgentPermissiveVerifierRefusesLANOrigin(t *testing.T) {
	var calls, verifies int
	anyPeer := func(context.Context, string) bool { verifies++; return true }
	s := NewServer(ServerConfig{Port: 8080, Agent: allAgentProviders(&calls), SelfMeshIPs: agentSelfIPs, PeerVerifier: anyPeer}, NewCollector(CollectorConfig{NodeName: "n"}))
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	for _, path := range readOnlyAgentPaths {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "192.168.1.50:54321"
		r = withLocalAddr(r, agentMeshIP+":8080")
		if code := serve(mux, r); code != http.StatusForbidden {
			t.Errorf("%s: LAN origin want 403, got %d", path, code)
		}
	}
	if calls != 0 {
		t.Fatalf("providers ran %d time(s) for a refused request", calls)
	}
	if verifies != 0 {
		t.Fatalf("peer verifier ran %d time(s); the mesh-origin check must refuse LAN sources before verification", verifies)
	}
}

// A self-dial: source and destination are both this node's own mesh IP.
// WhoIs resolves the node's own address to the node's own same-owner identity,
// so the peer verifier vouches for it; the gate must still refuse a source
// equal to a self mesh address, on every route. The self mesh IP set is
// snapshotted from the SelfMeshIPs callback once per request: the callback is
// called at most once per request, and a self set that changes between calls
// never widens the admission decision (the first snapshot, taken before the
// verifier runs, is the only one honored).
func TestAgentSelfDialRefused(t *testing.T) {
	sources := []string{agentMeshIP + ":40000", "[::ffff:" + agentMeshIP + "]:40000"}
	for _, src := range sources {
		t.Run(src, func(t *testing.T) {
			var calls int
			selfCalls := 0
			selfIPs := func() []netip.Addr { selfCalls++; return agentSelfIPs() }
			anyPeer := func(context.Context, string) bool { return true }
			s := NewServer(ServerConfig{Port: 8080, Agent: allAgentProviders(&calls), SelfMeshIPs: selfIPs, PeerVerifier: anyPeer}, NewCollector(CollectorConfig{NodeName: "n"}))
			mux := http.NewServeMux()
			s.registerAgentRoutes(mux)
			paths := append(append([]string{}, readOnlyAgentPaths...), sensitiveAgentPaths...)
			for _, path := range paths {
				selfCalls = 0
				r := httptest.NewRequest(agentMethod(path), path, nil)
				r.RemoteAddr = src
				r = withLocalAddr(r, agentMeshIP+":8080")
				if code := serve(mux, r); code != http.StatusForbidden {
					t.Errorf("%s: self-dial want 403, got %d", path, code)
					continue
				}
				if selfCalls > 1 {
					t.Errorf("%s: SelfMeshIPs callback called %d time(s) for one request, want at most 1", path, selfCalls)
				}
				if inReadOnly(path) && selfCalls != 1 {
					t.Errorf("%s: SelfMeshIPs callback called %d time(s) for one read-only request, want exactly 1 (the refusal must come from the self-dial check, which runs only after a single snapshot)", path, selfCalls)
				}
			}
			if calls != 0 {
				t.Fatalf("providers ran %d time(s) for self-dial requests", calls)
			}
		})
	}

	// The snapshot is taken before the verifier runs: a SelfMeshIPs callback
	// that stops reporting the self IP on its second call must not turn an
	// admitted self-dial into an admitted one.
	{
		var calls int
		selfCalls := 0
		flakySelf := func() []netip.Addr {
			selfCalls++
			if selfCalls == 1 {
				return agentSelfIPs()
			}
			return []netip.Addr{}
		}
		anyPeer := func(context.Context, string) bool { return true }
		s := NewServer(ServerConfig{Port: 8080, Agent: allAgentProviders(&calls), SelfMeshIPs: flakySelf, PeerVerifier: anyPeer}, NewCollector(CollectorConfig{NodeName: "n"}))
		mux := http.NewServeMux()
		s.registerAgentRoutes(mux)
		r := httptest.NewRequest(http.MethodGet, "/agent/worker-status", nil)
		r.RemoteAddr = agentMeshIP + ":40000"
		r = withLocalAddr(r, agentMeshIP+":8080")
		if code := serve(mux, r); code != http.StatusForbidden {
			t.Fatalf("self-dial with a changing SelfMeshIPs set: want 403, got %d", code)
		}
		if calls != 0 {
			t.Fatalf("providers ran %d time(s) for a refused self-dial", calls)
		}
	}
}

// A verified peer arriving on a mesh destination is still admitted even when
// its own source IP is not the one under test (guards the self-dial refusal
// from over-matching).
func TestAgentSelfDialRefusalDoesNotBlockOtherPeers(t *testing.T) {
	var calls int
	anyPeer := func(context.Context, string) bool { return true }
	s := NewServer(ServerConfig{Port: 8080, Agent: allAgentProviders(&calls), SelfMeshIPs: agentSelfIPs, PeerVerifier: anyPeer}, NewCollector(CollectorConfig{NodeName: "n"}))
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	r := httptest.NewRequest(http.MethodGet, "/agent/worker-status", nil)
	r.RemoteAddr = "100.64.0.5:54321"
	r = withLocalAddr(r, agentMeshIP+":8080")
	if code := serve(mux, r); code != http.StatusOK {
		t.Fatalf("want 200 for another peer, got %d", code)
	}
}

// The control mux serves every /agent/* route behind the coordinator gate and
// the gate runs before the handler.
func TestAgentControlRoutesBehindCoordinatorGate(t *testing.T) {
	var calls int
	s := NewServer(ServerConfig{Port: 8080, Agent: allAgentProviders(&calls)}, NewCollector(CollectorConfig{NodeName: "n"}))
	deny := func(http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }
	}
	passthrough := func(next http.HandlerFunc) http.HandlerFunc { return next }

	mux := http.NewServeMux()
	s.registerAgentControlRoutes(mux, deny)
	for _, path := range append(append([]string{}, readOnlyAgentPaths...), sensitiveAgentPaths...) {
		if code := serve(mux, vpnReq(agentMethod(path), path)); code != http.StatusForbidden {
			t.Errorf("%s: denied gate want 403, got %d", path, code)
		}
	}
	if calls != 0 {
		t.Fatalf("handler ran behind a denying gate")
	}

	mux = http.NewServeMux()
	s.registerAgentControlRoutes(mux, passthrough)
	for _, path := range append(append([]string{}, readOnlyAgentPaths...), sensitiveAgentPaths...) {
		if code := serve(mux, vpnReq(agentMethod(path), path)); code != http.StatusOK {
			t.Errorf("%s: control route want 200, got %d", path, code)
		}
	}
}

// bindAddr is loopback by default; the LAN bind is an explicit opt-in.
func TestStatusBindAddr(t *testing.T) {
	def := NewServer(ServerConfig{Port: 8123}, NewCollector(CollectorConfig{NodeName: "n"}))
	if got := def.bindAddr(); got != "127.0.0.1:8123" {
		t.Fatalf("default bind = %q, want loopback", got)
	}
	lan := NewServer(ServerConfig{Port: 8123, BindLAN: true}, NewCollector(CollectorConfig{NodeName: "n"}))
	if got := lan.bindAddr(); got != ":8123" {
		t.Fatalf("LAN opt-in bind = %q, want all interfaces", got)
	}
}
