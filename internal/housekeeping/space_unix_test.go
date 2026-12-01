//go:build linux || darwin

package housekeeping

import (
	"math"
	"os"
	"testing"
)

func TestAvailableSpaceExplicitRoot(t *testing.T) {
	if _, err := AvailableSpace(nil); err != ErrSpaceInput {
		t.Fatalf("nil root: got %v", err)
	}
	base := t.TempDir()
	root, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	_, err = AvailableSpace(root)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(base)
	if err != nil || len(entries) != 0 {
		t.Fatalf("inspection changed root entries: %d, %v", len(entries), err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := AvailableSpace(root); err != ErrSpaceRead {
		t.Fatalf("closed root: got %v", err)
	}
}

func TestCheckedAvailableBlocks(t *testing.T) {
	if got, err := checkedAvailableBlocks(3, 4096); err != nil || got != 12288 {
		t.Fatalf("valid blocks: got %d, %v", got, err)
	}
	for _, tc := range [][2]uint64{{1, 0}, {math.MaxUint64, 2}} {
		if _, err := checkedAvailableBlocks(tc[0], tc[1]); err != ErrSpaceRead {
			t.Fatalf("invalid blocks %v: got %v", tc, err)
		}
	}
}
