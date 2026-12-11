//go:build linux

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/services"
)

// An upgraded node whose unlimited-ocr.yml was refreshed to the build-based
// template but has no build context on disk must get the Dockerfile on the
// boot/module start path (startServiceForHost), which bypasses
// ensureComposeFile.
func TestStartPathMaterializesBuildContextForExistingCompose(t *testing.T) {
	t.Setenv("CITADEL_NODE_DIR", "")
	dir := writeManifestWithServices(t, []Service{{Name: "unlimited-ocr", Type: "docker", ComposeFile: "services/unlimited-ocr.yml"}})
	path := filepath.Join(dir, "services", "unlimited-ocr.yml")
	if err := os.WriteFile(path, []byte(services.ServiceMap["unlimited-ocr"]), 0600); err != nil {
		t.Fatal(err)
	}
	dockerfile := filepath.Join(dir, "services", "unlimited-ocr", "Dockerfile")
	if _, err := os.Stat(dockerfile); !os.IsNotExist(err) {
		t.Fatalf("precondition: Dockerfile should be absent, stat err=%v", err)
	}
	t.Setenv("PATH", t.TempDir())
	err := startServiceForHost("unlimited-ocr", path, func() int { return 1 }, func(string) (string, bool) {
		return "Adopted synthetic engine", true
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dockerfile)
	if err != nil {
		t.Fatalf("start path did not materialize the build context: %v", err)
	}
	if string(got) != services.UnlimitedOCRDockerfile {
		t.Fatal("materialized Dockerfile differs from the embedded one")
	}
}

func TestEnsureAuxFilesForStartBoundaries(t *testing.T) {
	dir := t.TempDir()
	servicesDir := filepath.Join(dir, "services")
	if err := os.MkdirAll(servicesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Compose absent: nothing is written.
	if err := ensureAuxFilesForStart("unlimited-ocr", filepath.Join(servicesDir, "unlimited-ocr.yml")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(servicesDir, "unlimited-ocr")); !os.IsNotExist(err) {
		t.Fatal("aux files written without a compose file", err)
	}
	// Custom compose path: never acquires embedded-file ownership.
	custom := filepath.Join(dir, "custom.yml")
	if err := os.WriteFile(custom, []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureAuxFilesForStart("unlimited-ocr", custom); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "unlimited-ocr")); !os.IsNotExist(err) {
		t.Fatal("aux files written for a custom compose path", err)
	}
	// Non-embedded service: no-op.
	if err := os.WriteFile(filepath.Join(servicesDir, "thirdparty.yml"), []byte("services: {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ensureAuxFilesForStart("thirdparty", filepath.Join(servicesDir, "thirdparty.yml")); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(servicesDir)
	if len(entries) != 1 {
		t.Fatalf("unexpected files written: %v", entries)
	}
}
