//go:build !windows

package network

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestLoadMeshSessionMarkerRejectsFIFO is the regression for the unbounded
// read: a FIFO at the marker path used to be opened and read before any type
// check, wedging the reader.
func TestLoadMeshSessionMarkerRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, meshSessionMarkerFile)
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}

	done := make(chan *MeshSessionMarker, 1)
	go func() { done <- LoadMeshSessionMarker(dir) }()
	select {
	case marker := <-done:
		if marker != nil {
			t.Fatalf("FIFO marker loaded: %+v", marker)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LoadMeshSessionMarker blocked on a FIFO")
	}
}

// A symlink to a perfectly valid marker must still be refused: the reader
// treats the marker path as a regular file it owns.
func TestLoadMeshSessionMarkerRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	if err := RecordMeshSessionObservation(dir, MeshSessionMarker{LastCheckAt: now, LastMapUpdateAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, meshSessionMarkerFile), target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, meshSessionMarkerFile)); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if marker := LoadMeshSessionMarker(dir); marker != nil {
		t.Fatalf("symlinked marker loaded: %+v", marker)
	}
}
