//go:build linux || darwin

package housekeeping

import (
	"os"
	"path/filepath"
	"testing"
)

func exclusionRoot(t *testing.T) (*os.Root, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "locks")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root, path
}

func TestCooperativeLeaseExcludesPruneAndProducer(t *testing.T) {
	root, _ := exclusionRoot(t)
	producerA, err := AcquireProducerLease(root, "cache-a")
	if err != nil {
		t.Fatal(err)
	}
	producerB, err := AcquireProducerLease(root, "cache-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquirePrunerLease(root, "cache-a"); err != ErrExclusionBusy {
		t.Fatalf("exclusive lease during producers: %v", err)
	}
	other, err := AcquirePrunerLease(root, "cache-b")
	if err != nil {
		t.Fatalf("independent target: %v", err)
	}
	_ = other.Close()
	_ = producerA.Close()
	if _, err := AcquirePrunerLease(root, "cache-a"); err != ErrExclusionBusy {
		t.Fatalf("exclusive lease before last producer exits: %v", err)
	}
	_ = producerB.Close()
	pruner, err := AcquirePrunerLease(root, "cache-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireProducerLease(root, "cache-a"); err != ErrExclusionBusy {
		t.Fatalf("producer during prune: %v", err)
	}
	if _, err := AcquirePrunerLease(root, "cache-a"); err != ErrExclusionBusy {
		t.Fatalf("second pruner: %v", err)
	}
	if err := pruner.Close(); err != nil {
		t.Fatal(err)
	}
	if err := pruner.Close(); err != nil {
		t.Fatalf("idempotent close: %v", err)
	}
	if next, err := AcquireProducerLease(root, "cache-a"); err != nil {
		t.Fatalf("producer after prune: %v", err)
	} else {
		_ = next.Close()
	}
}

func TestCooperativeLeaseRefusesUnsafeLockStorage(t *testing.T) {
	root, path := exclusionRoot(t)
	for _, id := range []string{"", "../other", "bad/id"} {
		if _, err := AcquirePrunerLease(root, id); err != ErrExclusionInput {
			t.Fatalf("id %q: %v", id, err)
		}
	}
	if _, err := AcquireProducerLease(nil, "cache-a"); err != ErrExclusionInput {
		t.Fatalf("nil root: %v", err)
	}

	for _, tc := range []struct {
		name string
		make func(string) error
	}{
		{"symlink", func(name string) error { return os.Symlink("outside", name) }},
		{"world-readable", func(name string) error {
			if err := os.WriteFile(name, nil, 0600); err != nil {
				return err
			}
			return os.Chmod(name, 0644)
		}},
		{"hardlink", func(name string) error {
			other := filepath.Join(path, "other")
			if err := os.WriteFile(other, nil, 0600); err != nil {
				return err
			}
			return os.Link(other, name)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := filepath.Join(path, "target-"+tc.name+".lock")
			if err := tc.make(name); err != nil {
				t.Fatal(err)
			}
			if _, err := AcquirePrunerLease(root, tc.name); err != ErrExclusionInput {
				t.Fatalf("unsafe lock accepted: %v", err)
			}
		})
	}
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := AcquirePrunerLease(root, "cache-a"); err != ErrExclusionInput {
		t.Fatalf("unsafe directory accepted: %v", err)
	}
}
