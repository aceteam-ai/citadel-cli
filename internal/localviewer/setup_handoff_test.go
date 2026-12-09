package localviewer

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func writeSetupToken(t *testing.T, dir string, info TokenInfo) {
	t.Helper()
	path := filepath.Join(dir, SetupDirName)
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, TokenFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func deadLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestAppHostedProbeRequiresNonce(t *testing.T) {
	dir := t.TempDir()
	srv := New(Config{TokenDir: dir, PrivateDir: SetupDirName, Setup: &SetupConfig{}, AppHosted: true})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if !AppHostedSetupActive(ctx, dir, nil) {
		t.Fatal("the real app-hosted setup server was not reported active")
	}
	url := "http://127.0.0.1:" + strconv.Itoa(srv.Port()) + "/api/app-hosted"
	nonce := randHex(16)
	for _, tc := range []struct {
		name   string
		nonce  string
		origin string
		want   int
	}{
		{name: "no nonce", want: http.StatusForbidden},
		{name: "malformed nonce", nonce: "not-hex", want: http.StatusForbidden},
		{name: "short nonce", nonce: "abcd", want: http.StatusForbidden},
		{name: "browser origin", nonce: nonce, origin: "http://127.0.0.1:" + strconv.Itoa(srv.Port()), want: http.StatusForbidden},
		{name: "valid nonce", nonce: nonce, want: http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.nonce != "" {
				req.Header.Set(setupNonceHeader, tc.nonce)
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
			if tc.want == http.StatusNoContent {
				if got, want := resp.Header.Get(setupProofHeader), setupProof(srv.mint, tc.nonce); got != want {
					t.Fatalf("proof = %q, want %q", got, want)
				}
			}
		})
	}
	srv.Close()
	if AppHostedSetupActive(ctx, dir, nil) {
		t.Fatal("closed setup server still looks active")
	}
}

func TestAppHostedSetupStaleTokenFileIsNotAHandoff(t *testing.T) {
	dir := t.TempDir()
	token := platform.ProcessIdentityToken()
	if token == 0 {
		t.Skip("this platform cannot read the current process identity")
	}
	live := TokenInfo{Port: deadLoopbackPort(t), Token: "secret", PID: os.Getpid(), Start: token, AppHosted: true}

	// A dead port is not a handoff, even with a live PID and start time.
	writeSetupToken(t, dir, live)
	if AppHostedSetupActive(context.Background(), dir, nil) {
		t.Fatal("a stale token file pointing at a dead port looked active")
	}

	// A reused live PID with a different start time is not the owner.
	writeSetupToken(t, dir, TokenInfo{Port: live.Port, Token: "secret", PID: os.Getpid(), Start: token + 1, AppHosted: true})
	if AppHostedSetupActive(context.Background(), dir, nil) {
		t.Fatal("a reused PID with a wrong start token looked active")
	}

	// No recorded start token never verifies.
	writeSetupToken(t, dir, TokenInfo{Port: live.Port, Token: "secret", PID: os.Getpid(), Start: 0, AppHosted: true})
	if AppHostedSetupActive(context.Background(), dir, nil) {
		t.Fatal("a token file with no start token looked active")
	}

	// A live local 204 server that does not know the private token cannot
	// forge the nonce-bound proof.
	var mu sync.Mutex
	var seen http.Header
	rogue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Header.Clone()
		mu.Unlock()
		nonce := r.Header.Get(setupNonceHeader)
		// Try to forge with everything the request carried.
		w.Header().Set(setupProofHeader, setupProof(nonce, nonce))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer rogue.Close()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(rogue.URL, "http://"))
	if err != nil || host != "127.0.0.1" {
		t.Fatalf("rogue server address %q: %v", rogue.URL, err)
	}
	portNum, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	writeSetupToken(t, dir, TokenInfo{Port: portNum, Token: "secret", PID: os.Getpid(), Start: token, AppHosted: true})
	if AppHostedSetupActive(context.Background(), dir, nil) {
		t.Fatal("a rogue 204 server that does not know the token looked active")
	}
	mu.Lock()
	defer mu.Unlock()
	if seen == nil {
		t.Fatal("the rogue server received no probe")
	}
	if seen.Get(setupNonceHeader) == "" {
		t.Fatal("the probe did not send a nonce")
	}
	if got := seen.Get("Authorization"); got != "" {
		t.Fatalf("the probe sent an Authorization header: %q", got)
	}
	for name, values := range seen {
		for _, value := range values {
			if strings.Contains(value, "secret") || strings.Contains(value, "Bearer") {
				t.Fatalf("the probe leaked a token in header %s: %q", name, value)
			}
		}
	}
}
