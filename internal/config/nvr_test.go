package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLoadNVRDefaultsToSelfHealOn pins #1295's shipped default: a node with a
// missing nvr.yaml keeps self-heal ON with the built-in stall dwell.
func TestLoadNVRDefaultsToSelfHealOn(t *testing.T) {
	got := LoadNVR(t.TempDir())
	if !got.SelfHealEnabled {
		t.Error("missing nvr.yaml disabled self-heal; the default must stay ON")
	}
	if got.StallSeconds != 0 {
		t.Errorf("StallSeconds = %d, want 0 (use the built-in dwell)", got.StallSeconds)
	}
}

func TestNVRRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := &NVR{SelfHealEnabled: false, StallSeconds: 90}
	if err := SaveNVR(dir, want); err != nil {
		t.Fatalf("SaveNVR: %v", err)
	}
	got := LoadNVR(dir)
	if *got != *want {
		t.Errorf("LoadNVR() = %+v, want %+v", got, want)
	}
}

// TestLoadNVRPartialFilePreservesDefaultOn proves a file that only tunes the
// dwell does not silently opt the node out: yaml.Unmarshal into the
// pre-initialized default keeps self_heal_enabled true.
func TestLoadNVRPartialFilePreservesDefaultOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "nvr.yaml"), []byte("stall_seconds: 42\n"), 0644); err != nil {
		t.Fatal(err)
	}
	got := LoadNVR(dir)
	if !got.SelfHealEnabled {
		t.Error("a partial nvr.yaml disabled self-heal; absent keys must keep the default")
	}
	if got.StallSeconds != 42 {
		t.Errorf("StallSeconds = %d, want 42", got.StallSeconds)
	}
}
