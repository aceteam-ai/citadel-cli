package cmd

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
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

func TestLocalModelsListCommandIsRegistered(t *testing.T) {
	command, _, err := rootCmd.Find([]string{"local", "models", "list"})
	if err != nil || command != localModelsCatalogCmd {
		t.Fatalf("local models list resolved to %v, %v", command, err)
	}
}

func TestLocalModelsListCommandPrintsCuratedCatalogOffline(t *testing.T) {
	var out bytes.Buffer
	command := &cobra.Command{}
	command.SetOut(&out)
	command.SetArgs(nil)
	if err := localModelsCatalogCmd.RunE(command, nil); err != nil {
		t.Fatalf("local models list failed: %v", err)
	}
	text := out.String()
	if !bytes.Contains([]byte(text), []byte("Qwen/")) {
		t.Fatalf("catalog output missing curated repos: %q", text)
	}
	if !bytes.Contains([]byte(text), []byte("sha256:")) {
		t.Fatalf("catalog output missing digests: %q", text)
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
