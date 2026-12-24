package cobrowseprofile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestPersistRefusesOversizeProfile verifies Persist enforces the same sealed
// size limit Materialize reads under, so an oversize profile is refused when it
// is sealed rather than written and then refused on every restore. The file is
// truncated, not filled, so the test costs no disk I/O and no large buffer:
// buildTar refuses it from the size metadata before streaming it.
func TestPersistRefusesOversizeProfile(t *testing.T) {
	dir := t.TempDir()
	name := "oversize-profile"
	h, err := OpenSealedHandle(dir, name, "test/v1", noopSealer{})
	if err != nil {
		t.Fatalf("OpenSealedHandle: %v", err)
	}
	defer h.Close()

	work := t.TempDir()
	big := filepath.Join(work, "big")
	f, err := os.Create(big)
	if err != nil {
		t.Fatalf("create big file: %v", err)
	}
	if err := f.Truncate(maxSealedBlobBytes + 1); err != nil {
		_ = f.Close()
		t.Skipf("truncate to oversize unavailable: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close big file: %v", err)
	}

	if err := h.Persist(work); !errors.Is(err, ErrProfileTooLarge) {
		t.Fatalf("Persist(oversize) = %v, want ErrProfileTooLarge", err)
	}
	if _, err := os.Stat(storePathIn(dir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oversize profile was written: %v", err)
	}
}
