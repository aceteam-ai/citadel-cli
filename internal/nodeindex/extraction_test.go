package nodeindex

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenMigratesLegacyIndexWithoutExtractionColumn(t *testing.T) {
	db := filepath.Join(t.TempDir(), "index.db")
	s, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the pre-extraction table shape.
	if _, err := s.db.Exec(`ALTER TABLE indexed_files DROP COLUMN extraction`); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(db)
	if err != nil {
		t.Fatalf("reopen legacy index: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.UpsertFileExtractedContext(ctx, "/ws/a.pdf", "h", 1, 1, "m", 1, "pdf_text_layer", []Chunk{{Index: 0, Text: "t", Embedding: []float32{1}}}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.FileExtraction(ctx, "/ws/a.pdf"); err != nil || got != "pdf_text_layer" {
		t.Fatalf("extraction = %q, %v", got, err)
	}
	// The legacy writer records "unrecorded".
	if err := s.UpsertFile("/ws/b.md", "h", 1, 1, "m", 1, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.FileExtraction(ctx, "/ws/b.md"); got != "" {
		t.Fatalf("legacy upsert extraction = %q, want empty", got)
	}
	if got, _ := s.FileExtraction(ctx, "/ws/missing"); got != "" {
		t.Fatalf("missing file extraction = %q", got)
	}
}
