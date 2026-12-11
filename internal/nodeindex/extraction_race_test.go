package nodeindex

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

// Several processes can first-open a pre-migration index at once; every open
// must succeed, with the column added exactly once.
func TestConcurrentOpenOfLegacyIndexSucceeds(t *testing.T) {
	for round := 0; round < 20; round++ {
		db := filepath.Join(t.TempDir(), "index.db")
		s, err := Open(db)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`ALTER TABLE indexed_files DROP COLUMN extraction`); err != nil {
			t.Fatal(err)
		}
		s.Close()

		const n = 6
		var wg sync.WaitGroup
		errs := make([]error, n)
		start := make(chan struct{})
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, err := Open(db)
				if err == nil {
					st.Close()
				}
				errs[i] = err
			}()
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d opener %d: %v", round, i, err)
			}
		}
	}
}

func TestDocumentOutcomeIsKeyedByContentHash(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	if err := s.SetDocumentOutcomeContext(ctx, "/ws/a.pdf", "h1", OutcomeFailed); err != nil {
		t.Fatal(err)
	}
	if o, same, err := s.DocumentOutcomeContext(ctx, "/ws/a.pdf", "h1", 0); err != nil || !same || o != OutcomeFailed {
		t.Fatalf("same hash: %q %v %v", o, same, err)
	}
	if _, same, _ := s.DocumentOutcomeContext(ctx, "/ws/a.pdf", "h2", 0); same {
		t.Fatal("a changed file must not match a remembered outcome")
	}
	// A successful index clears it.
	if err := s.UpsertFileExtractedContext(ctx, "/ws/a.pdf", "h2", 1, 1, "m", 1, "pdf_text_layer", []Chunk{{Index: 0, Text: "t", Embedding: []float32{1}}}); err != nil {
		t.Fatal(err)
	}
	if o, same, _ := s.DocumentOutcomeContext(ctx, "/ws/a.pdf", "h2", 0); same || o != "" {
		t.Fatalf("outcome survived a successful index: %q %v", o, same)
	}
	// Pruning.
	_ = s.SetDocumentOutcomeContext(ctx, "/ws/gone.pdf", "h", OutcomeNoText)
	if err := s.PruneDocumentOutcomesContext(ctx, func(p string) bool { return p != "/ws/gone.pdf" }); err != nil {
		t.Fatal(err)
	}
	if _, same, _ := s.DocumentOutcomeContext(ctx, "/ws/gone.pdf", "h", 0); same {
		t.Fatal("pruned outcome still present")
	}
}
