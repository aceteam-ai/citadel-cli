package platform

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeDockerLinuxEngineBoundsInheritedPipeWait(t *testing.T) {
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nsleep 3 &\nprintf 'linux\\n'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	start := time.Now()
	err := probeDockerLinuxEngine(context.Background())
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("probe error = %v, want inherited pipe wait limit", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("probe took %s with a 3s inherited pipe wait", elapsed)
	}
}

func TestProbeDockerLinuxEngineUsesStdoutDiagnostic(t *testing.T) {
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nprintf 'engine starting\\n'\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := probeDockerLinuxEngine(context.Background())
	if err == nil || !strings.Contains(err.Error(), "engine starting") {
		t.Fatalf("probe error = %v, want stdout diagnostic", err)
	}
}

func TestProbeDockerLinuxEngineUsesExplicitCLI(t *testing.T) {
	dir := t.TempDir()
	spoofed := filepath.Join(dir, "docker")
	trusted := filepath.Join(dir, "trusted-docker")
	if err := os.WriteFile(spoofed, []byte("#!/bin/sh\nprintf 'windows\\n'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trusted, []byte("#!/bin/sh\nprintf 'linux\\n'\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := probeDockerLinuxEngineWithCLI(context.Background(), trusted); err != nil {
		t.Fatalf("explicit CLI probe: %v", err)
	}
}
