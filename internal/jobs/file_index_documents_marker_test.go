package jobs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/doctext"
	"github.com/aceteam-ai/citadel-cli/internal/doctext/doctexttest"
)

// A document that failed or held no text is remembered by raw-file hash, so an
// unchanged one is not handed to the extraction child on every run, and a
// changed one is retried.
func TestFileIndexDoesNotReparseRememberedDocuments(t *testing.T) {
	tei := fakeTEI(t)
	t.Setenv("CITADEL_TEI_URL", tei.URL)
	t.Setenv("CITADEL_INDEX_DB", "")

	ws := t.TempDir()
	broken := writeDoc(t, ws, "broken.pdf", []byte("%PDF-1.4 not really a pdf"))
	writeDoc(t, ws, "scan.pdf", doctexttest.ImagePDF())
	writeDoc(t, ws, "ok.md", []byte("A database stores rows."))
	h := NewFileIndexHandler(ws, filepath.Join(t.TempDir(), "index.db"))

	before := doctext.ChildStarts()
	first := runDocIndex(t, h, ws, nil)
	if first.FilesFailed != 1 || first.FilesNoTextLayer != 1 {
		t.Fatalf("first = %+v", first)
	}
	if got := doctext.ChildStarts() - before; got != 2 {
		t.Fatalf("first run started %d children, want 2", got)
	}

	before = doctext.ChildStarts()
	second := runDocIndex(t, h, ws, nil)
	if second.FilesFailed != 1 || second.FilesNoTextLayer != 1 {
		t.Fatalf("second = %+v, want the same failures reported", second)
	}
	if got := doctext.ChildStarts() - before; got != 0 {
		t.Fatalf("unchanged documents were parsed again (%d children)", got)
	}

	// New bytes: retried, and now readable.
	if err := os.WriteFile(broken, doctexttest.PDF("the cat is fixed now"), 0o644); err != nil {
		t.Fatal(err)
	}
	before = doctext.ChildStarts()
	third := runDocIndex(t, h, ws, nil)
	if third.FilesIndexed != 1 || third.FilesFailed != 0 {
		t.Fatalf("third = %+v, want the repaired PDF indexed", third)
	}
	if got := doctext.ChildStarts() - before; got != 1 {
		t.Fatalf("changed document: %d children, want 1", got)
	}

	// A vanished document's remembered outcome is pruned with it.
	if err := os.Remove(filepath.Join(ws, "scan.pdf")); err != nil {
		t.Fatal(err)
	}
	runDocIndex(t, h, ws, nil)
	writeDoc(t, ws, "scan.pdf", doctexttest.ImagePDF())
	before = doctext.ChildStarts()
	runDocIndex(t, h, ws, nil)
	if got := doctext.ChildStarts() - before; got != 1 {
		t.Fatalf("re-created document: %d children, want 1 (stale outcome kept?)", got)
	}
}

func TestFileIndexInflateBombPDFFailsOneFileAndWalkContinues(t *testing.T) {
	if testing.Short() {
		t.Skip("allocates in a child process")
	}
	tei := fakeTEI(t)
	t.Setenv("CITADEL_TEI_URL", tei.URL)
	t.Setenv("CITADEL_INDEX_DB", "")

	ws := t.TempDir()
	writeDoc(t, ws, "bomb.pdf", doctexttest.PDFBomb(64<<20))
	writeDoc(t, ws, "z.md", []byte("A database stores rows."))
	h := NewFileIndexHandler(ws, filepath.Join(t.TempDir(), "index.db"))
	res := runDocIndex(t, h, ws, nil)
	if res.FilesIndexed != 1 || res.FilesFailed != 1 {
		t.Fatalf("result = %+v, want indexed=1 failed=1", res)
	}
}

func TestResolveIndexMaxDocBytesIsClamped(t *testing.T) {
	t.Setenv("CITADEL_INDEX_MAX_DOC_BYTES", "")
	if got := resolveIndexMaxDocBytes(map[string]string{"max_doc_bytes": "99999999999999"}); got != doctext.MaxFileBytesCeiling {
		t.Fatalf("payload not clamped: %d", got)
	}
	t.Setenv("CITADEL_INDEX_MAX_DOC_BYTES", "99999999999999")
	if got := resolveIndexMaxDocBytes(nil); got != doctext.MaxFileBytesCeiling {
		t.Fatalf("env not clamped: %d", got)
	}
}
