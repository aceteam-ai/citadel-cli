package localviewer

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestAppHostedProbeRequiresPrivateToken(t *testing.T) {
	dir := t.TempDir()
	srv := New(Config{TokenDir: dir, PrivateDir: SetupDirName, Setup: &SetupConfig{}, AppHosted: true})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !AppHostedSetupActive(ctx, dir, nil) {
		t.Fatal("private token did not identify the live app-hosted setup server")
	}
	url := "http://127.0.0.1:" + strconv.Itoa(srv.Port()) + "/api/app-hosted"
	for _, tc := range []struct {
		name   string
		token  string
		origin string
		want   int
	}{
		{name: "no token", want: http.StatusForbidden},
		{name: "browser origin", token: srv.mint, origin: "http://127.0.0.1:" + strconv.Itoa(srv.Port()), want: http.StatusForbidden},
		{name: "private token", token: srv.mint, want: http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
	srv.Close()
	if AppHostedSetupActive(ctx, dir, nil) {
		t.Fatal("closed setup server still looks active")
	}
}
