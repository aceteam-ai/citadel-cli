package rag

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/doctext/doctexttest"
)

// TestServiceIndexPDFThenQuery is the issue's acceptance path: a text-layer PDF
// beside text files is embedded and returned by Query with the PDF's path, and
// a scanned PDF is reported as having no text layer rather than silently skipped.
func TestServiceIndexPDFThenQuery(t *testing.T) {
	svc, ws := newTestService(t)
	writeFile(t, ws, "db.md", "A database stores rows. SQL is a query language.")
	writeFile(t, ws, "notes.txt", "Plain notes with nothing special.")
	writeFile(t, ws, "other.md", "More plain notes.")
	if err := os.WriteFile(filepath.Join(ws, "cats.pdf"), doctexttest.PDF("The cat sat on the mat with a kitten"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "scan.pdf"), doctexttest.ImagePDF(), 0o644); err != nil {
		t.Fatal(err)
	}

	idx, err := svc.Index(context.Background(), ws, "")
	if err != nil {
		t.Fatalf("Index: %v", err)
	}
	if idx.FilesIndexed != 4 || idx.FilesNoTextLayer != 1 || idx.FilesFailed != 0 {
		t.Fatalf("index result = %+v, want indexed=4 no_text_layer=1 failed=0", idx)
	}
	if idx.FilesByExtraction["pdf_text_layer"] != 1 {
		t.Fatalf("by extraction = %v", idx.FilesByExtraction)
	}

	res, err := svc.Query(context.Background(), "tell me about a kitten", 5)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(res.Hits) == 0 || filepath.Base(res.Hits[0].Path) != "cats.pdf" {
		t.Fatalf("top hit = %+v, want cats.pdf", res.Hits)
	}
	if !strings.Contains(res.Hits[0].Text, "kitten") {
		t.Fatalf("hit text = %q", res.Hits[0].Text)
	}
}
