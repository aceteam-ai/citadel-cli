//go:build linux || darwin

package housekeeping

import (
	"encoding/json"
	"fmt"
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
	all, err := ReadJournalStatusWithReceipts(root.Name())
	if err != nil || len(all.ObservedReceipts) != 2 || all.ObservedReceipts[0].TargetID != "cache-a" ||
		all.ObservedReceipts[1].TargetID != "cache-b" || all.LatestObservedReceipt == nil ||
		all.LatestObservedReceipt.TargetID != "cache-b" {
		t.Fatalf("bounded receipt history: %+v %v", all, err)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), root.Name()) {
		t.Fatalf("status reflected the journal path: %s %v", raw, err)
	}
	interrupted, err := BeginCleanup(root, now.Add(2*time.Hour), "cache-c", "uv_cache")
	if err != nil {
		t.Fatal(err)
	}
	during, err := ReadJournalStatusWithLatestReceipt(root.Name())
	if err != nil || during.State != "unsettled" || !during.Pending || during.CleanupEnabled ||
		during.LatestObservedReceipt == nil || during.LatestObservedReceipt.TargetID != "cache-b" {
		t.Fatalf("pending run changed status or prior receipt: %+v %v", during, err)
	}
	if err := interrupted.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := root.Lstat("pending.json"); err != nil {
		t.Fatal("status or close cleared the pending hold", err)
	}
	if err := root.WriteFile("run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.json", []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJournalStatusWithLatestReceipt(root.Name()); err != ErrJournalReceipt {
		t.Fatalf("invalid receipt accepted: %v", err)
	}
	if _, err := ReadJournalStatusWithReceipts(root.Name()); err != ErrJournalReceipt {
		t.Fatalf("invalid receipt accepted in history: %v", err)
	}
}

func TestJournalStatusReceiptHistoryRefusesOverflow(t *testing.T) {
	root, now := journalFixture(t)
	for i := range maxJournalReceipts + 1 {
		id := fmt.Sprintf("%032x", i)
		record := CleanupRecord{
			Version: 1, RunID: id, TargetID: "cache", Kind: "uv_cache",
			StartedAt: now, SettledAt: now.Add(time.Minute), Outcome: "completed",
		}
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := root.WriteFile("run-"+id+".json", append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ReadJournalStatusWithReceipts(root.Name()); err != ErrJournalReceipt {
		t.Fatalf("over-capacity history accepted: %v", err)
	}
}
