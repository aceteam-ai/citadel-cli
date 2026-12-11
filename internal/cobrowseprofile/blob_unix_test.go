//go:build !windows

package cobrowseprofile

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMaterializeRefusesSymlinkedBlob pins O_NOFOLLOW on the blob open: a
// symlink swapped in for the sealed blob must be refused, never followed to its
// target. Mutation check: removing O_NOFOLLOW makes the open follow the link,
// read the regular target and return a handle-shaped success here.
func TestMaterializeRefusesSymlinkedBlob(t *testing.T) {
	dir := t.TempDir()
	name := "symlink-profile"
	target := filepath.Join(t.TempDir(), "target.enc")
	if err := os.WriteFile(target, []byte("not a sealed blob"), 0o600); err != nil {
		t.Fatalf("write symlink target: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(dir, name+profileFileExt)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	h, err := OpenSealedHandle(dir, name, "test/v1", noopSealer{})
	if err != nil {
		t.Fatalf("OpenSealedHandle: %v", err)
	}
	defer h.Close()

	if err := h.Materialize(t.TempDir()); err == nil {
		t.Fatal("Materialize followed a symlinked blob")
	}
}
