package status

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func meshPeersServer(provider MeshPeersProvider) *Server {
	return NewServer(ServerConfig{MeshPeers: provider}, nil)
}

func TestMeshPeersRouteCarriesProtocol(t *testing.T) {
	srv := meshPeersServer(func(context.Context) ([]MeshPeer, error) {
		return []MeshPeer{
			{Hostname: "a", IP: "100.64.0.2", Online: true, Protocol: "wg-v1-ts-pqh-v1"},
			{Hostname: "b", IP: "100.64.0.3", Online: true, Protocol: "wg-v1"},
			{Hostname: "c", IP: "100.64.0.4"},
		}, nil
	})
	req := httptest.NewRequest(http.MethodGet, "/mesh/peers", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	srv.buildMux().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, body %s", rec.Code, rec.Body.String())
	}
	var env MeshPeersEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	if env.Source != MeshPeersSourceWorker || len(env.Peers) != 3 {
		t.Fatalf("envelope = %+v", env)
	}
	got := []string{env.Peers[0].Protocol, env.Peers[1].Protocol, env.Peers[2].Protocol}
	want := []string{"wg-v1-ts-pqh-v1", "wg-v1", ""}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("peer %d protocol = %q, want %q", i, got[i], want[i])
		}
	}
	if strings.Contains(rec.Body.String(), `"protocol":""`) {
		t.Fatalf("empty protocol must be omitted: %s", rec.Body.String())
	}
}

func TestMeshPeersRouteRefusesNonLoopbackAndForwarded(t *testing.T) {
	called := false
	srv := meshPeersServer(func(context.Context) ([]MeshPeer, error) {
		called = true
		return nil, nil
	})
	cases := []struct {
		name   string
		remote string
		header map[string]string
	}{
		{"mesh peer", "100.64.0.7:4000", nil},
		{"lan", "192.0.2.10:4000", nil},
		{"forwarded loopback", "127.0.0.1:4000", map[string]string{"X-Forwarded-For": "100.64.0.7"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/mesh/peers", nil)
			req.RemoteAddr = tc.remote
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			srv.buildMux().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("code = %d, want 403", rec.Code)
			}
		})
	}
	if called {
		t.Fatal("provider must not run for a refused caller")
	}
}

func TestMeshPeersRouteAbsentWithoutProvider(t *testing.T) {
	srv := NewServer(ServerConfig{}, nil)
	req := httptest.NewRequest(http.MethodGet, "/mesh/peers", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	srv.buildMux().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404 so a probe reads it as an older worker", rec.Code)
	}
}

func TestMeshPeersRouteProviderErrorIsOpaque(t *testing.T) {
	srv := meshPeersServer(func(context.Context) ([]MeshPeer, error) {
		return nil, errors.New("secret internal detail")
	})
	req := httptest.NewRequest(http.MethodGet, "/mesh/peers", nil)
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	srv.buildMux().ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestBoundMeshPeers(t *testing.T) {
	many := make([]MeshPeer, MeshPeersMaxPeers+5)
	if got := BoundMeshPeers(many); len(got) != MeshPeersMaxPeers {
		t.Fatalf("len = %d, want %d", len(got), MeshPeersMaxPeers)
	}
	long := strings.Repeat("x", 1000)
	got := BoundMeshPeers([]MeshPeer{{Hostname: long, Protocol: long}})
	if len(got[0].Hostname) != meshPeersFieldBytes || len(got[0].Protocol) != meshPeersFieldBytes {
		t.Fatalf("fields not bounded: %d %d", len(got[0].Hostname), len(got[0].Protocol))
	}
	if BoundMeshPeers(nil) == nil {
		t.Fatal("must not return nil")
	}
}
