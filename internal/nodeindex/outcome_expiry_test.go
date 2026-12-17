package nodeindex

import (
	"context"
	"testing"
	"time"
)

func TestFailedOutcomeExpiresButNoTextDoesNot(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	_ = s.SetDocumentOutcomeContext(ctx, "/ws/f.pdf", "h", OutcomeFailed)
	_ = s.SetDocumentOutcomeContext(ctx, "/ws/n.pdf", "h", OutcomeNoText)
	old := time.Now().Add(-10 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if _, err := s.db.Exec(`UPDATE document_outcomes SET recorded_at = ?`, old); err != nil {
		t.Fatal(err)
	}
	week := 7 * 24 * time.Hour
	if _, same, _ := s.DocumentOutcomeContext(ctx, "/ws/f.pdf", "h", week); same {
		t.Fatal("a failed outcome older than the TTL must be retried")
	}
	if _, same, _ := s.DocumentOutcomeContext(ctx, "/ws/f.pdf", "h", 0); !same {
		t.Fatal("without a TTL the outcome stands")
	}
	if _, same, _ := s.DocumentOutcomeContext(ctx, "/ws/n.pdf", "h", week); !same {
		t.Fatal("no_text is deterministic and does not expire")
	}
}
