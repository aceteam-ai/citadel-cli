//go:build linux || darwin

package housekeeping

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestJournalStatusOptInLatestReceiptIsValidatedAndReadOnly(t *testing.T) {
	root, now := journalFixture(t)
	for i, target := range []string{"cache-a", "cache-b"} {
		started := now.Add(time.Duration(i) * time.Hour)
		run, err := BeginCleanup(root, started, target, "uv_cache")
		if err != nil {
			t.Fatal(err)
		}
		if err := run.Settle(started.Add(time.Minute), uint64(i+1)); err != nil {
			t.Fatal(err)
		}
		if err := run.Close(); err != nil {
			t.Fatal(err)
		}
	}
	metadata, err := ReadJournalStatus(root.Name())
	if err != nil || metadata.LatestObservedReceipt != nil || metadata.ReceiptEntriesUnverified != 2 {
		t.Fatalf("default status changed: %+v %v", metadata, err)
	}
	got, err := ReadJournalStatusWithLatestReceipt(root.Name())
	if err != nil || got.LatestObservedReceipt == nil || got.LatestObservedReceipt.TargetID != "cache-b" ||
		got.LatestObservedReceipt.FreedBytes != 2 || got.Source != "journal_entries_and_validated_receipts" || got.CleanupEnabled {
		t.Fatalf("latest receipt status: %+v %v", got, err)
	}
	if got.ReceiptEntriesValidated != 2 {
		t.Fatalf("validated receipt count: %+v", got)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), root.Name()) {
		t.Fatalf("status reflected the journal path: %s %v", raw, err)
	}
	if err := root.WriteFile("run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.json", []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJournalStatusWithLatestReceipt(root.Name()); err != ErrJournalReceipt {
		t.Fatalf("invalid receipt accepted: %v", err)
	}
}
