package status

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newAgentMux builds a mux with only the agent routes registered, for testing.
func newAgentMux(p *AgentProviders) (*Server, *http.ServeMux) {
	s := NewServer(ServerConfig{Port: 8080, Version: "test", Agent: p, SelfMeshIPs: agentSelfIPs, PeerVerifier: testPeerVerifier}, NewCollector(CollectorConfig{NodeName: "n"}))
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	return s, mux
}

// testPeerVerifier vouches only for the one mesh peer vpnReq uses.
func testPeerVerifier(_ context.Context, remoteAddr string) bool {
	return strings.HasPrefix(remoteAddr, "100.64.0.5:")
}

// loopbackReq builds a direct loopback request.
func loopbackReq(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.RemoteAddr = "127.0.0.1:54321"
	return r
}

// newAgentControlMux builds a mux of the control-listener copy of the agent
// routes with the coordinator gate stubbed open, to exercise the handlers.
func newAgentControlMux(p *AgentProviders) (*Server, *http.ServeMux) {
	s := NewServer(ServerConfig{Port: 8080, Version: "test", Agent: p}, NewCollector(CollectorConfig{NodeName: "n"}))
	mux := http.NewServeMux()
	s.registerAgentControlRoutes(mux, func(next http.HandlerFunc) http.HandlerFunc { return next })
	return s, mux
}

// vpnReq builds a request from a mesh peer that testPeerVerifier vouches for.
func vpnReq(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.RemoteAddr = "100.64.0.5:54321"
	return withLocalAddr(r, agentMeshIP+":8080")
}

func TestAgentWorkerStatusOverVPN(t *testing.T) {
	called := false
	_, mux := newAgentMux(&AgentProviders{
		WorkerStatus: func() any { called = true; return map[string]any{"consuming": true} },
	})

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodGet, "/agent/worker-status"))

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if !called {
		t.Fatalf("provider not invoked")
	}
	var body map[string]any
	if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if body["consuming"] != true {
		t.Fatalf("unexpected body: %+v", body)
	}
}

func TestAgentRequiresAuthFromLAN(t *testing.T) {
	_, mux := newAgentMux(&AgentProviders{
		WorkerStatus: func() any { return map[string]any{} },
	})

	// A non-VPN origin without a token must be rejected (no tokenValidator set).
	r := httptest.NewRequest(http.MethodGet, "/agent/worker-status", nil)
	r.RemoteAddr = "192.168.1.50:1234"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 from LAN without token, got %d", w.Code)
	}
}

func TestAgentNilProviderReturns503(t *testing.T) {
	// Providers struct present but WorkerStatus nil -> 503.
	_, mux := newAgentMux(&AgentProviders{})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodGet, "/agent/worker-status"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for unwired provider, got %d", w.Code)
	}
}

func TestAgentControlRequiresPost(t *testing.T) {
	_, mux := newAgentControlMux(&AgentProviders{
		Resubscribe: func() (any, error) { return map[string]any{"ok": true}, nil },
	})
	// GET on a control endpoint must be 405.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodGet, "/agent/resubscribe"))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for GET on control endpoint, got %d", w.Code)
	}
	// POST works.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodPost, "/agent/resubscribe"))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for POST resubscribe, got %d", w.Code)
	}
}

func TestAgentLogsQueryParams(t *testing.T) {
	var got LogQuery
	_, mux := newAgentControlMux(&AgentProviders{
		Logs: func(q LogQuery) (string, error) { got = q; return "line1\nline2", nil },
	})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodGet, "/agent/logs?lines=50&level=error&grep=consume&since=5m"))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if got.Lines != 50 || got.Level != "error" || got.Grep != "consume" || got.Since != "5m" {
		t.Fatalf("query params not parsed: %+v", got)
	}
}

func TestVendorAgentsOverVPN(t *testing.T) {
	var gotRefresh bool
	_, mux := newAgentMux(&AgentProviders{
		VendorAgents: func(refresh bool) (any, error) {
			gotRefresh = refresh
			return map[string]any{"stale": false, "agents": []any{}}, nil
		},
	})

	// Default (no ?refresh) serves the cache: refresh must be false.
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodGet, "/agent/vendor-agents"))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if gotRefresh {
		t.Fatal("default request must pass refresh=false")
	}

	// ?refresh=1 forces a re-probe.
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodGet, "/agent/vendor-agents?refresh=1"))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with refresh, got %d", w.Code)
	}
	if !gotRefresh {
		t.Fatal("?refresh=1 must pass refresh=true to the provider")
	}
}

func TestVendorAgentsRequiresAuthFromLAN(t *testing.T) {
	_, mux := newAgentMux(&AgentProviders{
		VendorAgents: func(bool) (any, error) { return map[string]any{}, nil },
	})
	r := httptest.NewRequest(http.MethodGet, "/agent/vendor-agents", nil)
	r.RemoteAddr = "192.168.1.50:1234"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 from LAN without token, got %d", w.Code)
	}
}

func TestVendorAgentsNilProviderReturns503(t *testing.T) {
	_, mux := newAgentMux(&AgentProviders{}) // VendorAgents unwired
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodGet, "/agent/vendor-agents"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for unwired VendorAgents, got %d", w.Code)
	}
}

func TestVendorAgentsRejectsPost(t *testing.T) {
	_, mux := newAgentMux(&AgentProviders{
		VendorAgents: func(bool) (any, error) { return map[string]any{}, nil },
	})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodPost, "/agent/vendor-agents"))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 for POST on read endpoint, got %d", w.Code)
	}
}

func TestRegisterAgentRoutesNoopWhenNil(t *testing.T) {
	// No panic and no routes when providers are nil.
	s := NewServer(ServerConfig{Port: 8080}, NewCollector(CollectorConfig{NodeName: "n"}))
	mux := http.NewServeMux()
	s.registerAgentRoutes(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, vpnReq(http.MethodGet, "/agent/worker-status"))
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 (route not registered) when providers nil, got %d", w.Code)
	}
}
