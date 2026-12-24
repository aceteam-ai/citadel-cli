package jobs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/doctext/doctexttest"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/nodeindex"
)

type docIndexResult struct {
	FilesSeen         int            `json:"files_seen"`
	FilesIndexed      int            `json:"files_indexed"`
	FilesSkipped      int            `json:"files_skipped"`
	FilesFailed       int            `json:"files_failed"`
	FilesTooLarge     int            `json:"files_skipped_too_large"`
	FilesNoTextLayer  int            `json:"files_no_text_layer"`
	FilesByExtraction map[string]int `json:"files_by_extraction"`
	FilesRemoved      int            `json:"files_removed"`
}

func runDocIndex(t *testing.T, h *FileIndexHandler, ws string, extra map[string]string) docIndexResult {
	t.Helper()
	payload := map[string]string{"path": ws}
	for k, v := range extra {
		payload[k] = v
	}
	out, err := h.Execute(JobContext{}, &nexus.Job{ID: "doc", Type: "FILE_INDEX", Payload: payload})
	if err != nil {
		t.Fatalf("FILE_INDEX: %v", err)
	}
	var res docIndexResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("unmarshal: %v (%s)", err, out)
	}
	return res
}

func writeDoc(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFileIndexExtractsDocumentsAndReportsOutcomes(t *testing.T) {
	tei := fakeTEI(t)
	t.Setenv("CITADEL_TEI_URL", tei.URL)
	t.Setenv("CITADEL_INDEX_DB", "")

	ws := t.TempDir()
	writeDoc(t, ws, "notes.md", []byte("A database stores rows."))
	pdfPath := writeDoc(t, ws, "cats.pdf", doctexttest.PDF("The cat sat on the mat with a kitten"))
	writeDoc(t, ws, "memo.docx", doctexttest.DOCX("SQL is a query language for the database."))
	writeDoc(t, ws, "scan.pdf", doctexttest.ImagePDF())
	writeDoc(t, ws, "broken.pdf", []byte("%PDF-1.4 this is not really a pdf"))

	dbPath := filepath.Join(t.TempDir(), "index.db")
	h := NewFileIndexHandler(ws, dbPath)

	res := runDocIndex(t, h, ws, nil)
	if res.FilesSeen != 5 || res.FilesIndexed != 3 || res.FilesNoTextLayer != 1 || res.FilesFailed != 1 || res.FilesSkipped != 0 {
		t.Fatalf("result = %+v, want seen=5 indexed=3 no_text_layer=1 failed=1 skipped=0", res)
	}
	if res.FilesByExtraction["text"] != 1 || res.FilesByExtraction["pdf_text_layer"] != 1 || res.FilesByExtraction["docx_xml"] != 1 {
		t.Fatalf("by extraction = %v", res.FilesByExtraction)
	}

	store, err := nodeindex.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if m, _ := store.FileExtraction(context.Background(), pdfPath); m != "pdf_text_layer" {
		t.Fatalf("recorded extraction = %q", m)
	}
	if _, indexed, _ := store.FileHash(filepath.Join(ws, "scan.pdf")); indexed {
		t.Fatal("a scanned PDF must not be indexed")
	}

	// A semantic search for the PDF's subject returns a chunk with the PDF path.
	search := NewFileSemanticSearchHandler(ws, dbPath)
	sout, err := search.Execute(JobContext{}, &nexus.Job{ID: "s", Type: "FILE_SEMANTIC_SEARCH", Payload: map[string]string{"query": "tell me about my cat"}})
	if err != nil {
		t.Fatal(err)
	}
	var sres struct {
		Hits []struct {
			Path string `json:"path"`
			Text string `json:"text"`
		} `json:"hits"`
	}
	if err := json.Unmarshal(sout, &sres); err != nil || len(sres.Hits) == 0 {
		t.Fatalf("search: %v %s", err, sout)
	}
	if sres.Hits[0].Path != pdfPath || !strings.Contains(sres.Hits[0].Text, "kitten") {
		t.Fatalf("top hit = %+v, want the PDF chunk", sres.Hits[0])
	}

	// Unchanged documents are skipped by hash, not re-extracted or re-embedded.
	again := runDocIndex(t, h, ws, nil)
	if again.FilesIndexed != 0 || again.FilesSkipped != 3 || again.FilesNoTextLayer != 1 || again.FilesFailed != 1 {
		t.Fatalf("rerun = %+v, want indexed=0 skipped=3 no_text_layer=1 failed=1", again)
	}
}

func TestFileIndexMalformedPDFNeverAbortsWalk(t *testing.T) {
	tei := fakeTEI(t)
	t.Setenv("CITADEL_TEI_URL", tei.URL)
	t.Setenv("CITADEL_INDEX_DB", "")

	ws := t.TempDir()
	good := doctexttest.PDF("a database of cat photos")
	writeDoc(t, ws, "a-truncated.pdf", good[:len(good)/3])
	writeDoc(t, ws, "b-garbage.pdf", []byte{0x25, 0x50, 0x44, 0x46, 0x2d, 0xff, 0x00, 0x01})
	writeDoc(t, ws, "z-good.md", []byte("A database stores rows."))

	h := NewFileIndexHandler(ws, filepath.Join(t.TempDir(), "index.db"))
	res := runDocIndex(t, h, ws, nil)
	if res.FilesFailed != 2 || res.FilesIndexed != 1 {
		t.Fatalf("result = %+v, want failed=2 indexed=1", res)
	}
}

func TestFileIndexDocumentSizeCapAndScannedReplacement(t *testing.T) {
	tei := fakeTEI(t)
	t.Setenv("CITADEL_TEI_URL", tei.URL)
	t.Setenv("CITADEL_INDEX_DB", "")

	ws := t.TempDir()
	p := writeDoc(t, ws, "a.pdf", doctexttest.PDF("the cat is here"))
	dbPath := filepath.Join(t.TempDir(), "index.db")
	h := NewFileIndexHandler(ws, dbPath)

	// Above the raw document cap: reported as too large, nothing indexed.
	res := runDocIndex(t, h, ws, map[string]string{"max_doc_bytes": "50"})
	if res.FilesTooLarge != 1 || res.FilesIndexed != 0 {
		t.Fatalf("result = %+v, want too_large=1", res)
	}

	if res := runDocIndex(t, h, ws, nil); res.FilesIndexed != 1 {
		t.Fatalf("result = %+v, want indexed=1", res)
	}

	// The file is replaced by a scan: stale rows must go, and it is reported.
	if err := os.WriteFile(p, doctexttest.ImagePDF(), 0o644); err != nil {
		t.Fatal(err)
	}
	res = runDocIndex(t, h, ws, nil)
	if res.FilesNoTextLayer != 1 || res.FilesIndexed != 0 {
		t.Fatalf("result = %+v, want no_text_layer=1", res)
	}
	store, err := nodeindex.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if files, chunks, _ := store.Stats(); files != 0 || chunks != 0 {
		t.Fatalf("stale rows remain: files=%d chunks=%d", files, chunks)
	}
}
