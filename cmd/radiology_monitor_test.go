package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRadiologyHealthGate(t *testing.T) {
	probed := false
	if !radiologyHealthGate(true, func() bool { probed = true; return false }) {
		t.Fatal("lockfile entry must enable the monitor")
	}
	if probed {
		t.Fatal("container probe must be skipped when the lockfile answers")
	}
	if !radiologyHealthGate(false, func() bool { return true }) {
		t.Fatal("an existing container must enable the monitor")
	}
	if radiologyHealthGate(false, func() bool { return false }) {
		t.Fatal("no module and no container must leave the monitor off")
	}
}

func TestRadiologyPasswordFrom(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "radiology.env"), []byte("PACS_AET=SYNTH\nRADIOLOGY_HTTP_PASSWORD=synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pw, ok, err := radiologyPasswordFrom(dir)
	if err != nil || !ok || pw != "synthetic" {
		t.Fatalf("got %q %v %v", pw, ok, err)
	}
	if _, ok, err := radiologyPasswordFrom(t.TempDir()); ok || err != nil {
		t.Fatalf("no env file: ok=%v err=%v", ok, err)
	}
}
