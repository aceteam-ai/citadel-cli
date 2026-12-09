//go:build !linux && !darwin

package housekeeping

import (
	"os"
	"testing"
)

func TestJournalStatusUnsupportedDoesNotWrite(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := InspectJournal(root); err != ErrJournalUnsupported {
		t.Fatal(err)
	}
	dir, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil || len(names) != 0 {
		t.Fatal("unsupported status wrote", names, err)
	}
}
