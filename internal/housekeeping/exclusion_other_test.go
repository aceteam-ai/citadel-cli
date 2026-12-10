//go:build !linux && !darwin

package housekeeping

import (
	"os"
	"testing"
)

func TestCooperativeLeaseUnsupported(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := AcquireProducerLease(root, "cache-a"); err != ErrExclusionUnsupported {
		t.Fatalf("producer: %v", err)
	}
	if _, err := AcquirePrunerLease(root, "cache-a"); err != ErrExclusionUnsupported {
		t.Fatalf("pruner: %v", err)
	}
}
