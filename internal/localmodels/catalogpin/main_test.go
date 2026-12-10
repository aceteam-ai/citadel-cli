package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Errorf("encode response: %v", err)
	}
}

func TestPinModelRequestsTreeAtPinnedRevision(t *testing.T) {
	const repo = "acme/tiny-gguf"
	const file = "tiny-q4_k_m.gguf"
	sha := strings.Repeat("a", 40)
	digest := strings.Repeat("b", 64)

	var treeRequest string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/models/" + repo:
			writeJSON(t, w, map[string]any{
				"id":       repo,
				"sha":      sha,
				"gated":    false,
				"cardData": map[string]any{"license": "apache-2.0"},
			})
		case "/models/" + repo + "/tree/" + sha:
			treeRequest = r.URL.RequestURI()
			writeJSON(t, w, []map[string]any{{
				"path": file,
				"size": 42,
				"lfs":  map[string]any{"oid": digest, "size": 42},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	model, err := pinModel(server.Client(), server.URL, repo, file)
	if err != nil {
		t.Fatalf("pinModel() error = %v", err)
	}
	if model.Revision != sha {
		t.Fatalf("pinned revision = %q, want %q", model.Revision, sha)
	}
	if !strings.Contains(treeRequest, sha) {
		t.Fatalf("tree request %q does not name the pinned revision %s", treeRequest, sha)
	}
	if !strings.Contains(treeRequest, "recursive=true") {
		t.Fatalf("tree request %q is not recursive", treeRequest)
	}
}

func TestPinModelRefusesGatedRepositories(t *testing.T) {
	const repo = "acme/tiny-gguf"
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name  string
		gated any
	}{
		{"manual", "manual"},
		{"auto", "auto"},
		{"true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(t, w, map[string]any{
					"id":       repo,
					"sha":      sha,
					"gated":    tc.gated,
					"cardData": map[string]any{"license": "apache-2.0"},
				})
			}))
			defer server.Close()

			if _, err := pinModel(server.Client(), server.URL, repo, "tiny.gguf"); err == nil {
				t.Fatalf("gated value %v accepted", tc.gated)
			}
		})
	}
}

func TestPinModelRefusesUnsafeLicense(t *testing.T) {
	const repo = "acme/tiny-gguf"
	sha := strings.Repeat("a", 40)
	for _, license := range []string{"", "Apache-2.0\x1b[31m", "Apache-2.0\n", strings.Repeat("a", 65)} {
		t.Run(license, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(t, w, map[string]any{
					"id":       repo,
					"sha":      sha,
					"gated":    false,
					"cardData": map[string]any{"license": license},
				})
			}))
			defer server.Close()

			if _, err := pinModel(server.Client(), server.URL, repo, "tiny.gguf"); err == nil {
				t.Fatalf("license %q accepted", license)
			}
		})
	}
}
