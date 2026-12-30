package services

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureEngineCacheDirCreatesTheMountedDirectory(t *testing.T) {
	base := filepath.Join(t.TempDir(), "citadel-cache")
	dir, err := EnsureEngineCacheDir(base, "llamacpp")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(base, LlamaCppCacheDirName); dir != want {
		t.Fatalf("dir = %q, want %q", dir, want)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("directory not created: %v", err)
	}
	// llamampere shares llamacpp's directory; a second call is a no-op.
	if again, err := EnsureEngineCacheDir(base, "llamampere"); err != nil || again != dir {
		t.Fatalf("shared dir = %q, %v; want %q", again, err, dir)
	}
}

func TestEnsureEngineCacheDirLeavesExistingDirectoryAlone(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, BonsaiCacheDirName)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureEngineCacheDir(base, "bonsai"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("existing directory mode changed to %v", info.Mode().Perm())
	}
}

func TestEnsureEngineCacheDirSkipsUnknownEngineAndEmptyBase(t *testing.T) {
	base := t.TempDir()
	if dir, err := EnsureEngineCacheDir(base, "not-an-engine"); dir != "" || err != nil {
		t.Fatalf("unknown engine: %q, %v", dir, err)
	}
	if dir, err := EnsureEngineCacheDir("", "llamacpp"); dir != "" || err != nil {
		t.Fatalf("empty base: %q, %v", dir, err)
	}
	entries, err := os.ReadDir(base)
	if err != nil || len(entries) != 0 {
		t.Fatalf("created %v (%v)", entries, err)
	}
}

func TestEnsureEngineCacheDirRefusesAFileAtThePath(t *testing.T) {
	base := t.TempDir()
	if err := os.WriteFile(filepath.Join(base, LlamaCppCacheDirName), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureEngineCacheDir(base, "llamacpp"); err == nil {
		t.Fatal("expected an error for a file at the cache path")
	}
}

func withCacheDirOwner(t *testing.T, st storeDirStat, uid int) {
	t.Helper()
	origStat, origUID := statStoreDir, processUID
	t.Cleanup(func() { statStoreDir, processUID = origStat, origUID })
	statStoreDir = func(string) (storeDirStat, error) { return st, nil }
	processUID = func() int { return uid }
}

func TestCheckEngineCacheDirWritable(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		st      storeDirStat
		uid     int
		refused bool
	}{
		{"owned and writable", storeDirStat{UID: 1000, OwnerKnown: true, Perm: 0o755, PermsKnown: true}, 1000, false},
		{"created by the runtime as root", storeDirStat{UID: 0, OwnerKnown: true, Perm: 0o755, PermsKnown: true}, 1000, true},
		{"owner lacks search permission", storeDirStat{UID: 1000, OwnerKnown: true, Perm: 0o655, PermsKnown: true}, 1000, true},
		{"citadel runs as root", storeDirStat{UID: 1000, OwnerKnown: true, Perm: 0o755, PermsKnown: true}, 0, false},
		{"owner unknown (windows)", storeDirStat{}, 1000, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withCacheDirOwner(t, tc.st, tc.uid)
			err := CheckEngineCacheDirWritable(dir)
			if got := errors.Is(err, ErrEngineCacheDirNotWritable); got != tc.refused {
				t.Fatalf("refused = %v (%v), want %v", got, err, tc.refused)
			}
		})
	}
}

func TestCheckEngineCacheDirWritableMissingDirectoryPasses(t *testing.T) {
	withCacheDirOwner(t, storeDirStat{UID: 0, OwnerKnown: true}, 1000)
	if err := CheckEngineCacheDirWritable(filepath.Join(t.TempDir(), "absent")); err != nil {
		t.Fatalf("missing dir refused: %v", err)
	}
	if err := CheckEngineCacheDirWritable(""); err != nil {
		t.Fatalf("empty dir refused: %v", err)
	}
}
