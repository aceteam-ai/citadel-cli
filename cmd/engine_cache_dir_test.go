package cmd

import (
	"os"
	"path/filepath"
	"testing"

	svcports "github.com/aceteam-ai/citadel-cli/services"
)

// startServiceForHostMode pre-creates the engine's default cache directory as
// the invoking user (citadel-cli#682), so the container runtime never creates
// the bind source as root.
func TestEnsureDefaultEngineCacheDirCreatesOwnedMountSource(t *testing.T) {
	home := t.TempDir()
	useCmdFixtureHome(t, home)

	ensureDefaultEngineCacheDir("bonsai")
	dir := filepath.Join(home, "citadel-cache", svcports.BonsaiCacheDirName)
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("bonsai cache dir not created: %v", err)
	}

	// A service with no cache table entry creates nothing.
	ensureDefaultEngineCacheDir("not-an-engine")
	entries, err := os.ReadDir(filepath.Join(home, "citadel-cache"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("unexpected cache entries %v (%v)", entries, err)
	}
}
