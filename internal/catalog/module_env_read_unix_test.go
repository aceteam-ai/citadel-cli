//go:build !windows

package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadModuleEnvValue(t *testing.T) {
	dir := t.TempDir()
	if err := writeEnvFile(filepath.Join(dir, "radiology.env"), map[string]string{
		"RADIOLOGY_HTTP_PASSWORD": "synthetic=value",
		"PACS_AET":                "SYNTH",
	}); err != nil {
		t.Fatal(err)
	}
	v, ok, err := ReadModuleEnvValue(dir, "radiology", "RADIOLOGY_HTTP_PASSWORD")
	if err != nil || !ok || v != "synthetic=value" {
		t.Fatalf("got %q %v %v", v, ok, err)
	}
	if _, ok, err := ReadModuleEnvValue(dir, "radiology", "MISSING"); err != nil || ok {
		t.Fatalf("missing key: ok=%v err=%v", ok, err)
	}
	if _, ok, err := ReadModuleEnvValue(dir, "absent", "X"); err != nil || ok {
		t.Fatalf("missing file: ok=%v err=%v", ok, err)
	}
}

func TestReadModuleEnvValueRefusals(t *testing.T) {
	const secret = "synthetic-secret-do-not-leak"
	dir := t.TempDir()
	real := filepath.Join(dir, "real.env")
	if err := os.WriteFile(real, []byte("K="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(real, filepath.Join(dir, "link.env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(real, filepath.Join(dir, "hard.env")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "dir.env"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.env"), []byte(strings.Repeat("#", maxModuleEnvFileBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, module := range []string{"link", "hard", "dir", "big", "../real", ""} {
		v, ok, err := ReadModuleEnvValue(dir, module, "K")
		if err == nil || ok || v != "" {
			t.Errorf("%q: got %q %v %v, want refusal", module, v, ok, err)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("%q: error leaks content: %v", module, err)
		}
	}
}
