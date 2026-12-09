//go:build linux || darwin

package lanerun

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadProfilesReadsAPrivateFileAndRefusesLooseOnes(t *testing.T) {
	reg := supportedRegistry(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ProfileFileName)
	if err := os.WriteFile(path, []byte(goodProfileYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	set, err := LoadProfiles(dir, reg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := set.Lookup("lane-a"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProfiles(dir, reg); err == nil || reasonOf(t, err) != ReasonProfileInvalid {
		t.Fatalf("a world-readable profile file loaded: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProfiles(dir, reg); err == nil {
		t.Fatal("a profile file in an open directory loaded")
	}
	if _, err := LoadProfiles(filepath.Join(dir, "missing"), reg); err == nil {
		t.Fatal("a missing directory loaded")
	}
}
