//go:build !windows

package cobrowseprofile

import (
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// noopSealer satisfies Sealer for tests that fail before unsealing.
type noopSealer struct{}

func (noopSealer) Seal(string, []byte) ([]byte, error)   { return nil, nil }
func (noopSealer) Unseal(string, []byte) ([]byte, error) { return nil, nil }
func (noopSealer) Lock()                                 {}

// TestMaterializeFIFOWithoutBlocking is the regression for a FIFO swapped in for
// the sealed blob: Materialize must refuse it promptly instead of blocking in
// open(2) while it still holds the profile lock.
func TestMaterializeFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	name := "fifo-profile"
	if err := unix.Mkfifo(filepath.Join(dir, name+profileFileExt), 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	h, err := OpenSealedHandle(dir, name, "test/v1", noopSealer{})
	if err != nil {
		t.Fatalf("OpenSealedHandle: %v", err)
	}
	defer h.Close()

	done := make(chan error, 1)
	go func() { done <- h.Materialize(t.TempDir()) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO accepted as a sealed blob")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Materialize blocked opening a FIFO")
	}
}
