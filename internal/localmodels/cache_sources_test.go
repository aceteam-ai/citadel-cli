package localmodels

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCacheSourcesPersistOrderAndRejectRelativePaths(t *testing.T) {
	base := t.TempDir()
	settings := filepath.Join(base, "local", "models", "cache-sources.json")
	first := filepath.Join(base, "first")
	second := filepath.Join(base, "second")
	for _, path := range []string{first, second} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := AddCacheSource(settings, "relative"); err == nil {
		t.Fatal("relative cache source accepted")
	}
	for _, source := range []string{first, second, first} {
		if err := AddCacheSource(settings, source); err != nil {
			t.Fatal(err)
		}
	}
	paths, err := LoadCacheSources(settings)
	if err != nil || len(paths) != 2 || paths[0] != first || paths[1] != second {
		t.Fatalf("cache source order = %v, %v", paths, err)
	}
}
