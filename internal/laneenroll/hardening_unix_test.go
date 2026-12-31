//go:build !windows

package laneenroll

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStoreRefusesLooseDirectory(t *testing.T) {
	store := approvedStore(t)
	enrollFixture(t, store, "lane-a", "fixture-secret-token-aaaaaa")
	dir := filepath.Join(store.NodeDir, storeDirName, "lanes")
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("lane-a"); !errors.Is(err, ErrCredsMissing) {
		t.Fatalf("loose lane directory was read: %v", err)
	}
	if err := store.Save("lane-a", fixtureGrant()); !errors.Is(err, ErrStorage) {
		t.Fatalf("loose lane directory was written: %v", err)
	}
	if err := os.Chmod(filepath.Join(store.NodeDir, storeDirName), 0o750); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.HostApproved(); ok || !errors.Is(err, ErrStorage) {
		t.Fatalf("loose store root accepted: ok=%v err=%v", ok, err)
	}
}

func TestStoreRefusesSymlinkedDirectoryAndLeaf(t *testing.T) {
	store := approvedStore(t)
	enrollFixture(t, store, "lane-a", "fixture-secret-token-aaaaaa")
	lanes := filepath.Join(store.NodeDir, storeDirName, "lanes")
	moved := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Rename(lanes, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, lanes); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("lane-a"); !errors.Is(err, ErrCredsMissing) {
		t.Fatalf("symlinked lane directory was followed: %v", err)
	}
	if err := os.Remove(lanes); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(moved, lanes); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("lane-a"); err != nil {
		t.Fatalf("restored lane failed to load: %v", err)
	}
	if err := os.Symlink(lanePath(store, "lane-a"), lanePath(store, "lane-b")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load("lane-b"); !errors.Is(err, ErrCredsMissing) {
		t.Fatalf("symlinked blob was followed: %v", err)
	}
}
