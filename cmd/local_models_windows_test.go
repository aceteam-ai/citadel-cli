//go:build windows

package cmd

import (
	"os"
	"path/filepath"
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
