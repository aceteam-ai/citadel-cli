package localmodels

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestDownloadEngineArchiveFakeRelease(t *testing.T) {
	payload := []byte("pinned engine archive")
	digest := sha256.Sum256(payload)
	asset := EngineAsset{Name: "fixture.zip", Size: int64(len(payload)), SHA256: fmt.Sprintf("%x", digest)}
	for _, tc := range []struct {
		name, body string
		bad        bool
	}{
		{name: "valid", body: string(payload)},
		{name: "changed", body: "PINNED engine archive", bad: true},
		{name: "short", body: "short", bad: true},
		{name: "long", body: string(payload) + "x", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			var output bytes.Buffer
			allowed := func(u *url.URL) bool { return u.Host == server.Listener.Addr().String() }
			err := downloadEngineArchive(context.Background(), server.Client(), asset, server.URL, allowed, &output)
			if (err != nil) != tc.bad {
				t.Fatalf("downloadEngineArchive() error = %v, bad = %v", err, tc.bad)
			}
		})
	}
}

func TestReleaseAssetHostRefusesOtherOrigins(t *testing.T) {
	for _, tc := range []struct {
		address string
		allowed bool
	}{
		{address: "https://github.com/ggml-org/llama.cpp/releases/download/b12977/engine.zip", allowed: true},
		{address: "https://release-assets.githubusercontent.com/asset", allowed: true},
		{address: "http://github.com/asset"},
		{address: "https://github.com.evil.test/asset"},
		{address: "https://github.com:444/asset"},
		{address: "https://user@github.com/asset"},
	} {
		parsed, err := url.Parse(tc.address)
		if err != nil {
			t.Fatal(err)
		}
		if got := releaseAssetHost(parsed); got != tc.allowed {
			t.Errorf("releaseAssetHost(%q) = %v, want %v", tc.address, got, tc.allowed)
		}
	}
}
