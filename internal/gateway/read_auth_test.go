package gateway

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/terminal"
)

type statusReadTokenStub struct{}

func (statusReadTokenStub) ValidateToken(token, orgID string) (*terminal.TokenInfo, error) {
	if token == "valid-token" && orgID == "org-test" {
		return &terminal.TokenInfo{OrgID: orgID}, nil
	}
	return nil, errors.New("invalid token")
}

func TestGatewayStatusReadIdentity(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer upstream.Close()
	address := upstream.Listener.Addr().String()
	for _, tc := range []struct {
		name          string
		id            *MeshPeerIdentity
		remote, token string
		allow         bool
		want          int
	}{
		{"unverified", nil, "100.64.0.2:1234", "", false, http.StatusForbidden},
		{"same owner", sameOwnerID(), "100.64.0.2:1234", "", false, http.StatusOK},
		{"foreign owner", &MeshPeerIdentity{LoginName: "other@example.invalid", StableID: "peer-2", OwnerID: "owner-2"}, "100.64.0.2:1234", "", false, http.StatusForbidden},
		{"allowlisted", &MeshPeerIdentity{LoginName: "platform@example.invalid", StableID: "peer-3", OwnerID: "owner-3"}, "100.64.0.2:1234", "", true, http.StatusOK},
		{"org token", nil, "192.0.2.1:1234", "valid-token", false, http.StatusOK},
		{"loopback CLI", nil, "127.0.0.1:1234", "", false, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := NewServer(Config{})
			gw.SetMeshResolver(&borrowAuthResolver{id: tc.id})
			if tc.allow {
				gw.SetV1AllowedLogins(func() (map[string]bool, error) { return map[string]bool{"platform@example.invalid": true}, nil })
			}
			gw.SetStatusReadTokenValidator(statusReadTokenStub{}, "org-test")
			gw.registerProxy("/status", &Upstream{Address: address})
			r := httptest.NewRequest(http.MethodGet, "/status", nil)
			r.RemoteAddr = tc.remote
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			gw.BuildHandler().ServeHTTP(rec, r)
			if rec.Code != tc.want {
				t.Fatalf("got %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

// All proxy read routes use the same gate. A forwarded loopback request must
// prove its identity through a verified peer or a valid org token.
func TestGatewayStatusReadPathsFailClosed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer upstream.Close()
	gw := NewServer(Config{})
	gw.SetMeshResolver(&borrowAuthResolver{id: &MeshPeerIdentity{LoginName: "other@example.invalid", StableID: "peer-2", OwnerID: "owner-2"}})
	gw.SetStatusReadTokenValidator(statusReadTokenStub{}, "org-test")
	for _, path := range []string{"/status", "/worker", "/services", "/resources", "/services/list"} {
		gw.registerProxy(path, &Upstream{Address: upstream.Listener.Addr().String()})
		for _, header := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP"} {
			for _, token := range []string{"", "valid-token"} {
				r := httptest.NewRequest(http.MethodGet, path, nil)
				r.RemoteAddr = "127.0.0.1:1234"
				r.Header.Add(header, "")
				want := http.StatusForbidden
				if token != "" {
					r.Header.Set("Authorization", "Bearer "+token)
					want = http.StatusOK
				}
				rec := httptest.NewRecorder()
				gw.BuildHandler().ServeHTTP(rec, r)
				if rec.Code != want {
					t.Errorf("%s %s token=%v: status %d, want %d", path, header, token != "", rec.Code, want)
				}
			}
		}
	}
}
