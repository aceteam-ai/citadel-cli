package rag

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWatcherOverWorkspaceIndexesNewFile drives the default workspace watch
// (citadel-cli#2446) end to end: a watcher rooted at the workspace, with the
// index DB in its default place beside it, picks up a file written after Start
// and makes it searchable through the workspace-mode Service, which reads the
// same index.db the dispatched FILE_SEMANTIC_SEARCH uses. Temp dirs and a fake
// TEI only.
func TestWatcherOverWorkspaceIndexesNewFile(t *testing.T) {
	tei := fakeTEI(t)
	t.Setenv("CITADEL_TEI_URL", tei.URL)
	t.Setenv("CITADEL_INDEX_DB", "")
	t.Setenv("CITADEL_EMBEDDING_MODEL", "")
	t.Setenv("CITADEL_INDEX_HNSW", "false")

	ws := filepath.Join(t.TempDir(), "workspace")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := NewWatcher([]string{ws}, ws, "")
	if err != nil {
		t.Fatalf("NewWatcher: %v", err)
	}
	w.SetDebounceDelay(50 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer w.Close()
	w.Start(ctx)

	// A file landing in a subdirectory created after Start, as an upload or a
	// copy into a new folder would.
	sub := filepath.Join(ws, "uploads")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // let the new dir's watch register
	writeFile(t, sub, "felines.md", "The cat sat on the mat. A kitten is a small feline.")

	search := New(ws, "")
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, qerr := search.Query(context.Background(), "kitten", 5)
		if qerr == nil {
			for _, h := range res.Hits {
				if strings.HasSuffix(h.Path, "felines.md") {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("file written into the watched workspace was not searchable: res=%+v err=%v", res, qerr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
