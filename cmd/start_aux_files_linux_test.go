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

// Control Center start and restart run their own compose up, so they must
// materialize a build-based service's build context like every other start
// path. A refreshed unlimited-ocr.yml with no services/unlimited-ocr/ on disk
// would otherwise compose-up against a missing build context.
func TestControlCenterStartPathsMaterializeBuildContextForExistingCompose(t *testing.T) {
	for action, change := range map[string]func(string, func() int) error{
		"start":   ccStartServiceForHost,
		"restart": ccRestartServiceForHost,
	} {
		t.Run(action, func(t *testing.T) {
			t.Setenv("CITADEL_NODE_DIR", "")
			t.Setenv("CITADEL_WORKSPACE", t.TempDir())
			dir := writeManifestWithServices(t, []Service{{Name: "unlimited-ocr", Type: "docker", ComposeFile: "services/unlimited-ocr.yml", DesiredStatus: "stopped"}})
			path := filepath.Join(dir, "services", "unlimited-ocr.yml")
			if err := os.WriteFile(path, []byte(services.ServiceMap["unlimited-ocr"]), 0600); err != nil {
				t.Fatal(err)
			}
			dockerfile := filepath.Join(dir, "services", "unlimited-ocr", "Dockerfile")
			if _, err := os.Stat(dockerfile); !os.IsNotExist(err) {
				t.Fatalf("precondition: Dockerfile should be absent, stat err=%v", err)
			}
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "docker"), []byte("#!/bin/sh\nexit 37\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			t.Setenv("CITADEL_CONTAINER_RUNTIME", "docker")
			// CUDA-only admission needs GPU evidence; the fake engine then fails
			// the compose up, but the build context must already be on disk.
			if err := change("unlimited-ocr", func() int { return 1 }); err == nil {
				t.Fatal("fake engine did not refuse the compose up")
			}
			got, err := os.ReadFile(dockerfile)
			if err != nil {
				t.Fatalf("%s path did not materialize the build context: %v", action, err)
			}
			if string(got) != services.UnlimitedOCRDockerfile {
				t.Fatal("materialized Dockerfile differs from the embedded one")
			}
		})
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
