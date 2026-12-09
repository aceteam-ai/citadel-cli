//go:build linux || darwin

package housekeeping

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type deviceInfo struct {
	os.FileInfo
	stat *syscall.Stat_t
}

func (info deviceInfo) Sys() any { return info.stat }

func TestInspectTreeDeviceBoundaryEvidence(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	parent, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	child, err := os.Stat(filepath.Join(dir, "child"))
	if err != nil || !sameFilesystem(parent, child) {
		t.Fatal("same-device fixture rejected", err)
	}
	stat := *child.Sys().(*syscall.Stat_t)
	stat.Dev++
	if sameFilesystem(parent, deviceInfo{FileInfo: child, stat: &stat}) {
		t.Fatal("nested device accepted")
	}
	if sameFilesystem(parent, deviceInfo{FileInfo: child}) {
		t.Fatal("missing device metadata accepted")
	}
	root := openFixtureRoot(t, dir)
	if _, err := InspectTree(context.Background(), root, TreeLimits{MaxEntries: 8, MaxDepth: 2}); err != nil {
		t.Fatal("same-device traversal failed", err)
	}
}

func TestInspectTreeRefusesSpecialEntryWithoutOpeningIt(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "fixture-pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	root := openFixtureRoot(t, dir)
	got, err := InspectTree(context.Background(), root, TreeLimits{MaxEntries: 8, MaxDepth: 4})
	if err != ErrTreeUnsupported || got != (TreeInventory{}) {
		t.Fatal("special entry accepted", got, err)
	}
}
