//go:build windows

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

func TestLocalModelsEngineKeyHasProtectedWindowsACL(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "local", "models")
	key, err := createLocalEngineKey(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(key)
	for _, dir := range []string{filepath.Dir(stateDir), stateDir} {
		if err := platform.ValidatePrivateDir(dir); err != nil {
			t.Fatalf("key directory %q has unsafe ACL: %v", dir, err)
		}
	}
	if err := platform.ValidatePrivateFile(key); err != nil {
		t.Fatalf("key file has unsafe ACL: %v", err)
	}
}

func TestLocalModelsRunRefusesVariantOutsidePinnedSet(t *testing.T) {
	model := filepath.Join(t.TempDir(), "model.gguf")
	if err := os.WriteFile(model, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	previous := localModelsVariant
	localModelsVariant = "../../outside"
	t.Cleanup(func() { localModelsVariant = previous })
	if err := localModelsRunCmd.RunE(localModelsRunCmd, []string{model}); err == nil ||
		!strings.Contains(err.Error(), "unknown Windows engine variant") {
		t.Fatalf("outside variant result = %v", err)
	}
}
