package network

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadMeshSessionMarkerRejectsOversizedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, meshSessionMarkerFile)
	data := make([]byte, meshSessionMarkerMaxBytes+1)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if marker := LoadMeshSessionMarker(dir); marker != nil {
		t.Fatalf("oversized marker loaded: %+v", marker)
	}
}

func TestLoadMeshSessionMarkerReadsRegularFile(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 10, 27, 20, 0, 0, 0, time.UTC)
	if err := RecordMeshSessionObservation(dir, MeshSessionMarker{LastCheckAt: now, LastMapUpdateAt: now}); err != nil {
		t.Fatal(err)
	}
	marker := LoadMeshSessionMarker(dir)
	if marker == nil || !marker.LastCheckAt.Equal(now) {
		t.Fatalf("regular marker not loaded: %+v", marker)
	}
}
