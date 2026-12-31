package cmd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCheckSavedDeviceCredentialRealProbe(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   savedCredentialState
	}{
		{"accepted", http.StatusOK, savedCredentialAccepted},
		{"unauthorized", http.StatusUnauthorized, savedCredentialRejected},
		{"forbidden", http.StatusForbidden, savedCredentialRejected},
		{"server error is not a rejection", http.StatusInternalServerError, savedCredentialUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			dc := &DeviceConfig{DeviceAPIToken: "tok", APIBaseURL: srv.URL}
			got := checkSavedDeviceCredential(context.Background(), dc, "", probeDeviceCredential)
			if got != tc.want {
				t.Fatalf("state = %v, want %v", got, tc.want)
			}
			if gotAuth != "Bearer tok" {
				t.Fatalf("probe did not send the saved token: %q", gotAuth)
			}
		})
	}
}

func TestCheckSavedDeviceCredentialNoTokenOrUnreachable(t *testing.T) {
	called := false
	probe := func(context.Context, string, string) error { called = true; return nil }
	if got := checkSavedDeviceCredential(context.Background(), nil, "https://api.example.test", probe); got != savedCredentialNone {
		t.Fatalf("nil config = %v, want none", got)
	}
	if got := checkSavedDeviceCredential(context.Background(), &DeviceConfig{RedisURL: "x"}, "https://api.example.test", probe); got != savedCredentialNone {
		t.Fatalf("no token = %v, want none", got)
	}
	if called {
		t.Fatal("probe ran without a token")
	}
	offline := func(context.Context, string, string) error { return errors.New("dial tcp: connection refused") }
	if got := checkSavedDeviceCredential(context.Background(), &DeviceConfig{DeviceAPIToken: "t"}, "https://api.example.test", offline); got != savedCredentialUnknown {
		t.Fatalf("offline = %v, want unknown", got)
	}
	var gotURL string
	rec := func(_ context.Context, u, _ string) error { gotURL = u; return nil }
	checkSavedDeviceCredential(context.Background(), &DeviceConfig{DeviceAPIToken: "t"}, "https://default.example.test", rec)
	if gotURL != "https://default.example.test" {
		t.Fatalf("default base URL not used: %q", gotURL)
	}
}

func TestInitReauthDecision(t *testing.T) {
	cases := []struct {
		name      string
		authkey   bool
		newDevice bool
		state     savedCredentialState
		force     bool
		reason    string
	}{
		{"accepted keeps credential", false, false, savedCredentialAccepted, false, ""},
		{"offline keeps credential", false, false, savedCredentialUnknown, false, ""},
		{"no credential", false, false, savedCredentialNone, false, ""},
		{"rejected forces sign-in", false, false, savedCredentialRejected, true, reauthReasonRejected},
		{"new-device never reuses", false, true, savedCredentialAccepted, true, reauthReasonNewDevice},
		{"new-device with no check", false, true, savedCredentialNone, true, reauthReasonNewDevice},
		{"authkey wins", true, true, savedCredentialRejected, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			force, reason := initReauthDecision(tc.authkey, tc.newDevice, tc.state)
			if force != tc.force || reason != tc.reason {
				t.Fatalf("got (%v, %q), want (%v, %q)", force, reason, tc.force, tc.reason)
			}
		})
	}
}
