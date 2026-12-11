package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nodeshare"
)

func TestSharingUserCredentialEnvWins(t *testing.T) {
	got, err := sharingUserCredentialFrom("env-user-key", &DeviceConfig{AceteamAPIKey: "config-user-key", DeviceAPIToken: "device-key"})
	if err != nil || got != "env-user-key" {
		t.Fatalf("credential = %q, err = %v", got, err)
	}
}

func TestSharingUserCredentialConfigKey(t *testing.T) {
	got, err := sharingUserCredentialFrom("", &DeviceConfig{AceteamAPIKey: "config-user-key", DeviceAPIToken: "device-key"})
	if err != nil || got != "config-user-key" {
		t.Fatalf("credential = %q, err = %v", got, err)
	}
}

func TestSharingUserCredentialNeverFallsBackToDeviceToken(t *testing.T) {
	got, err := sharingUserCredentialFrom("", &DeviceConfig{DeviceAPIToken: "device-key"})
	if err == nil {
		t.Fatalf("device token must not be accepted, got credential %q", got)
	}
	if !strings.Contains(err.Error(), "ACETEAM_API_KEY") {
		t.Fatalf("error should name the user credential: %v", err)
	}
}

func TestSharingAPIBaseURLUsesDeviceConfigThenDefault(t *testing.T) {
	if got := sharingAPIBaseURLFrom(&DeviceConfig{APIBaseURL: "https://api.example.test"}); got != "https://api.example.test" {
		t.Fatalf("base URL = %q", got)
	}
	old := authServiceURL
	authServiceURL = "https://default.example.test"
	t.Cleanup(func() { authServiceURL = old })
	if got := sharingAPIBaseURLFrom(nil); got != authServiceURL {
		t.Fatalf("default base URL = %q", got)
	}
}

func TestSharingOwnerDisplayPrefersNameAndId(t *testing.T) {
	cases := []struct {
		name string
		dc   *DeviceConfig
		want string
	}{
		{"name and id", &DeviceConfig{OrgName: "Acme", OrgID: "org-1"}, "Acme (org-1)"},
		{"name only", &DeviceConfig{OrgName: "Acme"}, "Acme"},
		{"id only", &DeviceConfig{OrgID: "org-1"}, "org-1"},
		{"none", nil, "unknown"},
	}
	for _, tc := range cases {
		if got := sharingOwnerDisplay(tc.dc); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestResolveSharingNodeIDPrefersLiveMesh(t *testing.T) {
	id := resolveSharingNodeIDWith(context.Background(),
		func(context.Context) string { return "mesh-123" },
		func(context.Context) bool { t.Fatal("must not reconnect when live id is present"); return false },
		func() string { t.Fatal("must not read persisted identity"); return "" })
	if id != "mesh-123" {
		t.Fatalf("id = %q", id)
	}
}

func TestResolveSharingNodeIDUsesPersistedIdentityAfterReconnect(t *testing.T) {
	live := func(context.Context) string { return "" }
	id := resolveSharingNodeIDWith(context.Background(), live,
		func(context.Context) bool { return false },
		func() string { return "persisted-mesh-id" })
	if id != "persisted-mesh-id" {
		t.Fatalf("id = %q", id)
	}
}

func TestResolveSharingNodeIDUsesLiveIDAfterReconnect(t *testing.T) {
	calls := 0
	live := func(context.Context) string {
		calls++
		if calls == 1 {
			return ""
		}
		return "mesh-after-reconnect"
	}
	id := resolveSharingNodeIDWith(context.Background(), live,
		func(context.Context) bool { return true },
		func() string { t.Fatal("must not read persisted identity when reconnect resolved it"); return "" })
	if id != "mesh-after-reconnect" {
		t.Fatalf("id = %q", id)
	}
}

func TestSharingURLUsesMeshIDWhenFabricNodeIDIsEmpty(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewEncoder(w).Encode(nodeshare.Sharing{
			NodeID:           "mesh-headscale-42",
			SharedWithOrgIDs: []string{},
		})
	}))
	defer srv.Close()

	dc := &DeviceConfig{FabricNodeID: "", OrgID: "owner-org"}
	if dc.FabricNodeID != "" {
		t.Fatal("fixture must leave FabricNodeID empty")
	}
	svc := newSharingService(srv.URL, "user-key", "mesh-headscale-42")
	if _, err := svc.List(context.Background()); err != nil {
		t.Fatalf("List: %v", err)
	}
	if gotPath != "/api/fabric/nodes/mesh-headscale-42/sharing" {
		t.Fatalf("path = %q, want the mesh id, not the empty fabric id or a node name", gotPath)
	}
}

func TestSharingCommandArgumentMustBeUUID(t *testing.T) {
	if err := nodeshare.ValidateOrgID("work"); err == nil {
		t.Fatal("expected non-uuid rejection")
	}
	if err := nodeshare.ValidateOrgID("11111111-1111-4111-8111-111111111111"); err != nil {
		t.Fatalf("uuid rejected: %v", err)
	}
}

func TestAdditionalSharingCandidatesExcludesOwner(t *testing.T) {
	orgs := []nodeshare.Organization{
		{ID: "org-a", Name: "Alpha"},
		{ID: "org-b", Name: "Beta"},
	}
	got := additionalSharingCandidates(orgs, "org-a")
	if len(got) != 1 || got[0].ID != "org-b" {
		t.Fatalf("candidates = %+v", got)
	}
}

func TestParseSharingChoice(t *testing.T) {
	cases := []struct {
		in    string
		count int
		want  int
	}{
		{"1", 2, 0},
		{"2\n", 2, 1},
		{"", 2, -1},
		{"0", 2, -1},
		{"3", 2, -1},
		{"work", 2, -1},
	}
	for _, tc := range cases {
		if got := parseSharingChoice(tc.in, tc.count); got != tc.want {
			t.Errorf("parseSharingChoice(%q, %d) = %d, want %d", tc.in, tc.count, got, tc.want)
		}
	}
}

func TestOrgDisplayNameStripsControlBytes(t *testing.T) {
	got := orgDisplayName(nodeshare.Organization{ID: "11111111-1111-4111-8111-111111111111", Name: "Evil\x1b]0;title\x07 Org"})
	if strings.ContainsAny(got, "\x1b\x07") || !strings.HasPrefix(got, "Evil") {
		t.Fatalf("orgDisplayName = %q", got)
	}
}

func TestSharingCommandCanonicalizesOrgID(t *testing.T) {
	const want = "11111111-1111-4111-8111-111111111111"
	for _, in := range []string{strings.ToUpper(want), "{" + want + "}", "urn:uuid:" + want} {
		got, err := nodeshare.CanonicalOrgID(in)
		if err != nil || got != want {
			t.Fatalf("CanonicalOrgID(%q) = %q, %v", in, got, err)
		}
	}
}
