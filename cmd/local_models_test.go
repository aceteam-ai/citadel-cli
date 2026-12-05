package cmd

import (
	"io"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
)

func TestLocalModelsInstallCommandIsRegistered(t *testing.T) {
	command, _, err := rootCmd.Find([]string{"local", "models", "engine", "install"})
	if err != nil || command != localModelsEngineInstallCmd {
		t.Fatalf("local models engine install resolved to %v, %v", command, err)
	}
	if variant, err := command.Flags().GetString("variant"); err != nil || variant != "auto" {
		t.Fatalf("default variant = %q, %v", variant, err)
	}
}

func TestLocalModelsRunCommandIsRegistered(t *testing.T) {
	command, _, err := rootCmd.Find([]string{"local", "models", "run", "model.gguf"})
	if err != nil || command != localModelsRunCmd {
		t.Fatalf("local models run resolved to %v, %v", command, err)
	}
}

func TestLocalModelsCacheAddCommandIsRegistered(t *testing.T) {
	command, _, err := rootCmd.Find([]string{"local", "models", "cache", "add", "cache-path"})
	if err != nil || command != localModelsCacheAddCmd {
		t.Fatalf("local models cache add resolved to %v, %v", command, err)
	}
	oldStateDir := localStateDir
	stateDir := filepath.Join(t.TempDir(), "local")
	localStateDir = func() string { return stateDir }
	t.Cleanup(func() { localStateDir = oldStateDir; command.SetOut(nil) })
	command.SetOut(io.Discard)
	source := t.TempDir()
	if err := command.RunE(command, []string{source}); err != nil {
		t.Fatal(err)
	}
	paths, err := localmodels.LoadCacheSources(localModelsCacheSettingsPath())
	if err != nil || len(paths) != 1 || paths[0] != source {
		t.Fatalf("registered add command stored %v, %v", paths, err)
	}
}
func TestLocalModelsEngineRootRejectsRelativeConfigDirectory(t *testing.T) {
	for _, dir := range []string{"", "relative", filepath.Join("relative", "Citadel")} {
		if root, err := localEngineRoot(dir); err == nil {
			t.Fatalf("relative config %q accepted as %q", dir, root)
		}
	}
	want := filepath.Join(t.TempDir(), "engines", "llama.cpp")
	if got, err := localEngineRoot(filepath.Dir(filepath.Dir(want))); err != nil || got != want {
		t.Fatalf("absolute engine root = %q, %v; want %q", got, err, want)
	}
}

func TestLocalModelsPullCommandIsRegistered(t *testing.T) {
	command, _, err := rootCmd.Find([]string{"local", "models", "pull", "example/model-GGUF", "Q4_K_M"})
	if err != nil || command != localModelsPullCmd {
		t.Fatalf("local models pull resolved to %v, %v", command, err)
	}
}
