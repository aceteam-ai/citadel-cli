package jobs

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/services"
)

// A default llamacpp cache directory the container runtime created as root is
// refused with a named, actionable error before any repo lookup or download,
// instead of the downloader failing on a bare permission error (citadel-cli#682).
func TestPullLlamaCppRefusesUnwritableDefaultCacheDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write any directory; the refusal is for an unprivileged node user")
	}
	dir := filepath.Join(t.TempDir(), services.LlamaCppCacheDirName)
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	origDir, origTree, origProvider := llamaCppCacheDirFn, hfRepoTreeFn, modelStoreConfigProvider
	t.Cleanup(func() { llamaCppCacheDirFn, hfRepoTreeFn, modelStoreConfigProvider = origDir, origTree, origProvider })
	llamaCppCacheDirFn = func() string { return dir }
	modelStoreConfigProvider = nil
	hfRepoTreeFn = func(context.Context, string) ([]hfTreeEntry, error) {
		t.Fatal("repo metadata fetched for a pull that must be refused first")
		return nil, nil
	}

	h := &ModelCachePullHandler{}
	_, err := h.pullLlamaCppGGUF(JobContext{}, "job-682", "example/Model-GGUF", "llamacpp", map[string]string{})
	if !errors.Is(err, services.ErrEngineCacheDirNotWritable) {
		t.Fatalf("err = %v, want ErrEngineCacheDirNotWritable", err)
	}
}

func TestEnsureDefaultEngineCacheDirBeforeStart(t *testing.T) {
	orig := engineCacheBaseFn
	t.Cleanup(func() { engineCacheBaseFn = orig })

	t.Run("creates the default mount source", func(t *testing.T) {
		base := filepath.Join(t.TempDir(), "citadel-cache")
		engineCacheBaseFn = func() string { return base }
		manifest := filepath.Join(t.TempDir(), "citadel.yaml")
		if err := os.WriteFile(manifest, []byte("services:\n  - name: llamacpp\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ensureDefaultEngineCacheDir(JobContext{}, manifest, "llamacpp")
		if info, err := os.Stat(filepath.Join(base, services.LlamaCppCacheDirName)); err != nil || !info.IsDir() {
			t.Fatalf("default cache dir not created: %v", err)
		}
	})

	t.Run("skips the default when a model_store is configured", func(t *testing.T) {
		base := filepath.Join(t.TempDir(), "citadel-cache")
		engineCacheBaseFn = func() string { return base }
		store := t.TempDir()
		manifest := filepath.Join(t.TempDir(), "citadel.yaml")
		body := "services:\n  - name: llamacpp\nmodel_store:\n  llamacpp: " + store + "\n"
		if err := os.WriteFile(manifest, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		ensureDefaultEngineCacheDir(JobContext{}, manifest, "llamacpp")
		if _, err := os.Stat(base); !os.IsNotExist(err) {
			t.Fatalf("default cache base created despite a configured store: %v", err)
		}
	})

	t.Run("empty base creates nothing", func(t *testing.T) {
		engineCacheBaseFn = func() string { return "" }
		ensureDefaultEngineCacheDir(JobContext{}, filepath.Join(t.TempDir(), "citadel.yaml"), "llamacpp")
	})
}
