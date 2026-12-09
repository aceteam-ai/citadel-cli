//go:build !linux && !darwin

package housekeeping

import (
	"os"
	"testing"
	"time"
)

func TestCleanupJournalUnsupportedBeforeWriting(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if run, err := BeginCleanup(root, time.Now(), "cache-a", "uv_cache"); run != nil || err != ErrJournalUnsupported {
		t.Fatalf("unsupported journal admitted: run=%v err=%v", run, err)
	}
	f, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil || len(names) != 0 {
		t.Fatalf("unsupported journal wrote entries: count=%d err=%v", len(names), err)
	}
}
