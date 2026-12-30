package cmd

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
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

func TestLocalModelsPullCommandIsRegistered(t *testing.T) {
	command, _, err := rootCmd.Find([]string{"local", "models", "pull", "example/model-GGUF", "Q4_K_M"})
	if err != nil || command != localModelsPullCmd {
		t.Fatalf("local models pull resolved to %v, %v", command, err)
	}
}

// Local tools find a running engine through its record. It exists only between
// ready and exit, and only for an engine whose served model name is known.
func TestRunLocalEnginePublishesRecordWhileReady(t *testing.T) {
	oldStateDir := localStateDir
	localDir := filepath.Join(t.TempDir(), "local")
	localStateDir = func() string { return localDir }
	t.Cleanup(func() { localStateDir = oldStateDir })
	stateDir := filepath.Join(localDir, "models")

	for _, served := range []string{"qwen-test", ""} {
		command := &cobra.Command{}
		command.SetContext(context.Background())
		command.SetOut(io.Discard)
		err := runLocalEngine(command, served, func(_ context.Context, keyPath string, port int, ready func() error) error {
			if _, ok, err := localmodels.ReadEngineRecord(stateDir); err != nil || ok {
				t.Errorf("served %q: record before ready: %v, %v", served, ok, err)
			}
			if err := ready(); err != nil {
				return err
			}
			got, ok, err := localmodels.ReadEngineRecord(stateDir)
			if err != nil || ok != (served != "") {
				t.Errorf("served %q: record after ready: %v, %v", served, ok, err)
			}
			if want := (localmodels.EngineRecord{Port: port, KeyFile: keyPath, Model: served}); ok && got != want {
				t.Errorf("record = %+v, want %+v", got, want)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("served %q: %v", served, err)
		}
		if _, ok, err := localmodels.ReadEngineRecord(stateDir); err != nil || ok {
			t.Errorf("served %q: record after exit: %v, %v", served, ok, err)
		}
	}
}
