package status

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestStatusReadRoutesRequirePeerOrOrgToken(t *testing.T) {
	s := NewServer(ServerConfig{
		OrgID:          "org-test",
		TokenValidator: &mockTokenValidator{validToken: "valid-token"},
		ReadPeerVerifier: func(_ context.Context, remote string) bool {
			return remote == "100.64.0.2:1234"
		},
		SelfMeshIPs: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("100.64.0.9")} },
	}, nil)
	mux := s.buildMux()
	check := func(path, remote, token string, forwarded bool, want int, local ...string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = remote
		localAddr := "100.64.0.9:8080"
		if len(local) > 0 {
			localAddr = local[0]
		}
		if localAddr != "" {
			la, err := net.ResolveTCPAddr("tcp", localAddr)
			if err != nil {
				t.Fatal(err)
			}
			r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, net.Addr(la)))
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		if forwarded {
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("%s from %s: got %d, want %d", path, remote, rec.Code, want)
		}
	}
	for _, path := range []string{"/status", "/worker", "/services", "/resources"} {
		check(path, "100.64.0.3:1234", "", false, http.StatusForbidden)
		check(path, "192.0.2.1:1234", "", false, http.StatusForbidden)
	}
	// citadel status first reads /worker directly over loopback without a token.
	check("/worker", "127.0.0.1:1234", "", false, http.StatusOK)
	for _, header := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP"} {
		r := httptest.NewRequest(http.MethodGet, "/worker", nil)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set(header, "100.64.0.2")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Errorf("loopback proxy hop with %s: got %d, want 200", header, rec.Code)
		}
	}
	check("/worker", "100.64.0.2:1234", "", false, http.StatusOK)
	check("/worker", "100.64.0.2:1234", "", false, http.StatusForbidden, "192.168.1.10:8080")
	check("/worker", "100.64.0.2:1234", "", false, http.StatusForbidden, "127.0.0.1:8080")
	check("/worker", "100.64.0.2:1234", "", false, http.StatusForbidden, "")
	check("/worker", "100.64.0.2:1234", "valid-token", false, http.StatusOK, "192.168.1.10:8080")
	check("/worker", "100.64.0.3:1234", "valid-token", false, http.StatusOK)
	check("/worker", "100.64.0.2:1234", "", true, http.StatusForbidden)
	check("/worker", "100.64.0.2:1234", "valid-token", true, http.StatusOK, "192.168.1.10:8080")
	check("/health", "100.64.0.3:1234", "", false, http.StatusOK)
	check("/ping", "100.64.0.3:1234", "", false, http.StatusOK)
	check("/gateway-cert.pem", "100.64.0.3:1234", "", false, http.StatusNoContent)
	s.selfMeshIPs = nil
	check("/worker", "100.64.0.2:1234", "", false, http.StatusForbidden)
	s.selfMeshIPs = func() []netip.Addr { return nil }
	check("/worker", "100.64.0.2:1234", "", false, http.StatusForbidden)
}

func TestStatusReadRejectsMeshWithoutVerifier(t *testing.T) {
	s := NewServer(ServerConfig{OrgID: "org-test"}, nil)
	for _, path := range []string{"/status", "/worker", "/services", "/resources"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.RemoteAddr = "100.64.0.2:1234"
		rec := httptest.NewRecorder()
		s.buildMux().ServeHTTP(rec, r)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s mesh read without verifier: got %d, want 403", path, rec.Code)
		}
	}
}
