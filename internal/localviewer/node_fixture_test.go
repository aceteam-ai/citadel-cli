package localviewer

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// runNodeFixture avoids the Windows command-line limit for page scripts.
func runNodeFixture(t *testing.T, node, script string) ([]byte, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.js")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	return exec.Command(node, path).CombinedOutput()
}
