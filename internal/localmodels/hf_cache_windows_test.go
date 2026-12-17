//go:build windows

package localmodels

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestHFCachePublishesWithPrivateWindowsACL(t *testing.T) {
	payload := []byte("cached model")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	server := httptest.NewServer(hfFixtureHandler(t, payload, digest, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("model file was requested from network")
	}))
	defer server.Close()
	source := t.TempDir()
	blob := filepath.Join(source, "models--example--model-GGUF", "blobs", digest)
	if err := platform.EnsurePrivateDir(filepath.Dir(blob)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, payload, 0600); err != nil {
		t.Fatal(err)
	}
	client := fakeHFClient(t, server)
	client.cachePaths = []string{source}
	result, err := client.download(context.Background(), t.TempDir(),
		HFModelRef{Repo: "example/model-GGUF", Revision: "main"}, "Q4_K_M")
	if err != nil || len(result.Files) != 1 {
		t.Fatalf("cache download = %+v, %v", result, err)
	}
	if err := platform.ValidatePrivateDir(filepath.Dir(result.Files[0])); err != nil {
		t.Fatal(err)
	}
	if err := platform.ValidatePrivateFile(result.Files[0]); err != nil {
		t.Fatal(err)
	}
}
