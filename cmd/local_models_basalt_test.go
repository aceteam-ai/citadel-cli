package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLocalBasaltRefusals(t *testing.T) {
	originalCaps, originalVariant := gpuComputeCapsFn, localModelsVariant
	t.Cleanup(func() { gpuComputeCapsFn, localModelsVariant = originalCaps, originalVariant })
	gpuComputeCapsFn = func() []string { return []string{"8.6"} }

	localModelsVariant = basaltVariant
	want := "compute capability 12.x"
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		want = "requires Windows x64"
	}
	if err := localModelsEngineInstallCmd.RunE(localModelsEngineInstallCmd, nil); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("install error = %v, want %q", err, want)
	}

	pack := filepath.Join(t.TempDir(), "m.basalt")
	if err := os.WriteFile(pack, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runLocalBasalt(localModelsRunCmd, pack); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("run error = %v, want %q", err, want)
	}
	localModelsVariant = "vulkan"
	if err := runLocalBasalt(localModelsRunCmd, pack); err == nil || !strings.Contains(err.Error(), "basalt engine") {
		t.Errorf("wrong variant error = %v", err)
	}
}
