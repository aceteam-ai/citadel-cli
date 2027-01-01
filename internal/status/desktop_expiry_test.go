package status

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

func TestDesktopRoutesRegisteredBeforePermissionGrant(t *testing.T) {
	dir := t.TempDir()
	p := config.DefaultPermissions()
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	allowed := func() bool {
		current, err := config.LoadPermissionsStrict(dir)
		return err == nil && current.Desktop
	}
	s := NewServer(ServerConfig{
		TokenValidator: &mockTokenValidator{validToken: "valid"},
		OrgID:          "org", EnableDesktop: true,
		DesktopAllowed: allowed,
	}, nil)
	mux := s.buildMux()
	for _, path := range []string{"/api/screenshot", "/api/actions"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, request)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("%s was not registered before the grant: %d", path, response.Code)
		}
	}
	gate := s.requireAuth(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	request := func() int {
		req := httptest.NewRequest(http.MethodGet, "/api/screenshot", nil)
		req.Header.Set("Authorization", "Bearer valid")
		rec := httptest.NewRecorder()
		gate(rec, req)
		return rec.Code
	}
	if got := request(); got != http.StatusForbidden {
		t.Fatalf("Desktop off: got %d, want 403", got)
	}
	deadline := time.Now().Add(time.Hour)
	if err := p.SetSurface("desktop", true, &deadline); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	if got := request(); got != http.StatusOK {
		t.Fatalf("Desktop on without rebuilding routes: got %d, want 200", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "permissions.yaml"), []byte("desktop: [broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := request(); got != http.StatusForbidden {
		t.Fatalf("unreadable policy: got %d, want 403", got)
	}
}

func TestDirectDesktopRoutesRecheckLivePermission(t *testing.T) {
	dir := t.TempDir()
	deadline := time.Now().Add(time.Hour)
	p := config.DefaultPermissions()
	if err := p.SetSurface("desktop", true, &deadline); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	allowed := func() bool {
		p, err := config.LoadPermissionsStrict(dir)
		return err == nil && p.Desktop
	}
	passcodeCalls := 0
	s := NewServer(ServerConfig{
		TokenValidator: &mockTokenValidator{validToken: "valid"},
		OrgID:          "org", EnableDesktop: true,
		DesktopAllowed: allowed,
		PasscodeVerifier: func(string) bool {
			passcodeCalls++
			return true
		},
	}, nil)
	request := func(handler http.Handler, method, path string) int {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer valid")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	gate := s.requireAuth(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	if got := request(gate, http.MethodGet, "/api/screenshot"); got != http.StatusOK {
		t.Fatalf("unexpired desktop grant: got %d", got)
	}
	if passcodeCalls != 1 {
		t.Fatalf("unexpired desktop grant: passcode verifier called %d times, want 1", passcodeCalls)
	}
	past := time.Now().Add(-time.Second)
	if err := p.SetSurface("desktop", true, &past); err != nil {
		t.Fatal(err)
	}
	if err := config.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	mux := s.buildMux()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/screenshot"},
		{http.MethodPost, "/api/actions"},
	} {
		if got := request(mux, tc.method, tc.path); got != http.StatusForbidden {
			t.Errorf("expired grant %s: got %d, want 403", tc.path, got)
		}
	}
	if got := request(gate, http.MethodGet, "/api/screenshot"); got != http.StatusForbidden {
		t.Fatalf("expiry not checked on next request: got %d", got)
	}
	if passcodeCalls != 1 {
		t.Fatalf("expired desktop grant invoked passcode verifier %d times, want 1", passcodeCalls)
	}
}
