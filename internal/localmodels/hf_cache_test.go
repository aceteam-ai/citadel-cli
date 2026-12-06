package localmodels

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestHFCacheUsesVerifiedPinnedRevisionBeforeNetwork(t *testing.T) {
	payload := []byte("cached GGUF fixture")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	var transfers atomic.Int32
	server := httptest.NewServer(hfFixtureHandler(t, payload, digest, func(w http.ResponseWriter, _ *http.Request) {
		transfers.Add(1)
		w.Write(payload)
	}))
	defer server.Close()
	bad, good := t.TempDir(), t.TempDir()
	relative := filepath.Join("models--example--model-GGUF", "snapshots", testHFCommit, "model-Q4_K_M.gguf")
	for _, source := range []string{bad, good} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(source, relative)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bad, relative), bytes.Repeat([]byte("x"), len(payload)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(good, relative), payload, 0600); err != nil {
		t.Fatal(err)
	}
	client := fakeHFClient(t, server)
	client.cachePaths = []string{bad, good}
	result, err := client.download(context.Background(), t.TempDir(),
		HFModelRef{Repo: "example/model-GGUF", Revision: "main"}, "Q4_K_M")
	if err != nil || transfers.Load() != 0 || len(result.Files) != 1 {
		t.Fatalf("cache result = %+v, %v; network transfers = %d", result, err, transfers.Load())
	}
	got, err := os.ReadFile(result.Files[0])
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("published cache bytes = %q, %v", got, err)
	}
}

func TestHFCacheMismatchFallsBackToNetwork(t *testing.T) {
	payload := []byte("network GGUF fixture")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	var transfers atomic.Int32
	server := httptest.NewServer(hfFixtureHandler(t, payload, digest, func(w http.ResponseWriter, _ *http.Request) {
		transfers.Add(1)
		w.Write(payload)
	}))
	defer server.Close()
	source := t.TempDir()
	blob := filepath.Join(source, "models--example--model-GGUF", "blobs", digest)
	if err := os.MkdirAll(filepath.Dir(blob), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, bytes.Repeat([]byte("x"), len(payload)), 0600); err != nil {
		t.Fatal(err)
	}
	otherRevision := filepath.Join(source, "models--example--model-GGUF", "snapshots",
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "model-Q4_K_M.gguf")
	if err := os.MkdirAll(filepath.Dir(otherRevision), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(otherRevision, payload, 0600); err != nil {
		t.Fatal(err)
	}
	client := fakeHFClient(t, server)
	client.cachePaths = []string{source}
	result, err := client.download(context.Background(), t.TempDir(),
		HFModelRef{Repo: "example/model-GGUF", Revision: "main"}, "Q4_K_M")
	if err != nil || transfers.Load() != 1 || len(result.Files) != 1 {
		t.Fatalf("fallback result = %+v, %v; network transfers = %d", result, err, transfers.Load())
	}
}
