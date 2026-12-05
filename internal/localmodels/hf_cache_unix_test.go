//go:build !windows

package localmodels

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHFCacheSnapshotLinkStaysInsideRepo(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "models--example--model-GGUF")
	blob := filepath.Join(repo, "blobs", "digest")
	snapshot := filepath.Join(repo, "snapshots", testHFCommit, "model-Q4_K_M.gguf")
	if err := os.MkdirAll(filepath.Dir(blob), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(snapshot), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blob, []byte("model"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("..", "..", "blobs", "digest"), snapshot); err != nil {
		t.Fatal(err)
	}
	if got, ok := containedCacheFile(repo, snapshot, 5); !ok || got != blob {
		t.Fatalf("snapshot link = %q, %v", got, ok)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("model"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, snapshot); err != nil {
		t.Fatal(err)
	}
	if _, ok := containedCacheFile(repo, snapshot, 5); ok {
		t.Fatal("snapshot escaped repository cache")
	}
}
