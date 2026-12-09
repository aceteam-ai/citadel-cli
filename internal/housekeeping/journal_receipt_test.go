//go:build linux || darwin

package housekeeping

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestJournalReceiptReadsRecordedMetadataWithoutChangingPending(t *testing.T) {
	root, now := journalFixture(t)
	run, err := BeginCleanup(root, now, "cache-a", "uv_cache")
	if err != nil {
		t.Fatal(err)
	}
	id := run.record.RunID
	if err := run.Settle(now.Add(time.Second), 123); err != nil {
		t.Fatal(err)
	}
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := BeginCleanup(root, now.Add(2*time.Second), "cache-b", "scratch")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	before, err := root.ReadFile("pending.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadJournalReceipt(root.Name(), id)
	if err != nil || got.Source != "recorded_cleanup_receipt" || got.CleanupEnabled || got.Record.RunID != id || got.Record.FreedBytes != 123 || got.Record.Outcome != "completed" {
		t.Fatalf("receipt=%+v err=%v", got, err)
	}
	after, err := root.ReadFile("pending.json")
	if err != nil || string(before) != string(after) {
		t.Fatal("reader changed pending evidence")
	}
	if _, err := BeginCleanup(root, now, "cache-c", "scratch"); err != ErrJournalBusy {
		t.Fatal("reader changed lock", err)
	}
}

func TestJournalReceiptRejectsMalformedOrUnboundRecords(t *testing.T) {
	root, now := journalFixture(t)
	id := strings.Repeat("a", 32)
	record := CleanupRecord{Version: 1, RunID: id, TargetID: "cache-a", Kind: "uv_cache", StartedAt: now, SettledAt: now.Add(time.Second), Outcome: "completed", FreedBytes: 12}
	valid, _ := json.Marshal(record)
	for name, change := range map[string]func(map[string]any){
		"version":  func(v map[string]any) { v["version"] = 2 },
		"binding":  func(v map[string]any) { v["run_id"] = strings.Repeat("b", 32) },
		"target":   func(v map[string]any) { v["target_id"] = "private/path" },
		"kind":     func(v map[string]any) { v["kind"] = "data_directory" },
		"outcome":  func(v map[string]any) { v["outcome"] = "pending" },
		"time":     func(v map[string]any) { v["settled_at"] = now.Add(-time.Second) },
		"missing":  func(v map[string]any) { delete(v, "freed_bytes") },
		"unknown":  func(v map[string]any) { v["private-field"] = "private-content" },
		"negative": func(v map[string]any) { v["freed_bytes"] = -1 },
		"null":     func(v map[string]any) { v["freed_bytes"] = nil },
		"case": func(v map[string]any) {
			v["FREED_BYTES"] = v["freed_bytes"]
			delete(v, "freed_bytes")
		},
	} {
		t.Run(name, func(t *testing.T) {
			var v map[string]any
			if err := json.Unmarshal(valid, &v); err != nil {
				t.Fatal(err)
			}
			change(v)
			raw, _ := json.Marshal(v)
			if err := root.WriteFile("run-"+id+".json", raw, 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := ReadJournalReceipt(root.Name(), id); err != ErrJournalReceipt || got.Record.RunID != "" {
				t.Fatalf("accepted %+v %v", got, err)
			}
		})
	}
	for _, raw := range []string{"", "null", "[]", string(valid) + "{}", strings.Repeat("x", 4097), strings.TrimSuffix(string(valid), "}") + `,"version":1}`} {
		if err := root.WriteFile("run-"+id+".json", []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadJournalReceipt(root.Name(), id); err != ErrJournalReceipt {
			t.Fatal("malformed record accepted", err)
		}
	}
}

func TestJournalReceiptRejectsForgedSkipOutcomes(t *testing.T) {
	root, now := journalFixture(t)
	id := strings.Repeat("a", 32)
	name := "run-" + id + ".json"
	record := CleanupRecord{Version: 1, RunID: id, TargetID: "cache-a", Kind: "uv_cache", StartedAt: now, SettledAt: now.Add(time.Second), Outcome: "skipped", SkipReason: "too_young"}
	for _, variant := range []struct {
		name string
		edit func(*CleanupRecord)
	}{
		{"valid", func(*CleanupRecord) {}},
		{"freed_bytes", func(r *CleanupRecord) { r.FreedBytes = 1 }},
		{"missing_reason", func(r *CleanupRecord) { r.SkipReason = "" }},
		{"arbitrary_reason", func(r *CleanupRecord) { r.SkipReason = "private/path" }},
		{"completed_with_reason", func(r *CleanupRecord) { r.Outcome = "completed" }},
	} {
		t.Run(variant.name, func(t *testing.T) {
			candidate := record
			variant.edit(&candidate)
			raw, err := json.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			if err := root.WriteFile(name, raw, 0600); err != nil {
				t.Fatal(err)
			}
			got, err := ReadJournalReceipt(root.Name(), id)
			if variant.name == "valid" {
				if err != nil || got.Record.Outcome != "skipped" || got.Record.SkipReason != "too_young" {
					t.Fatalf("valid skip refused: %+v %v", got, err)
				}
			} else if err != ErrJournalReceipt || got.Record.RunID != "" {
				t.Fatalf("forged skip accepted: %+v %v", got, err)
			}
		})
	}
	missingFreed, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	var missing map[string]any
	if err := json.Unmarshal(missingFreed, &missing); err != nil {
		t.Fatal(err)
	}
	delete(missing, "freed_bytes")
	missingFreed, err = json.Marshal(missing)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.WriteFile(name, missingFreed, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJournalReceipt(root.Name(), id); err != ErrJournalReceipt {
		t.Fatal("skipped receipt without freed_bytes accepted", err)
	}
}

func TestJournalReceiptRefusesUnselectedOrUnsafeFiles(t *testing.T) {
	for _, variant := range []string{"missing", "directory", "fifo", "symlink", "hardlink", "mode"} {
		t.Run(variant, func(t *testing.T) {
			root, now := journalFixture(t)
			id := strings.Repeat("a", 32)
			name := "run-" + id + ".json"
			path := filepath.Join(root.Name(), name)
			record := CleanupRecord{Version: 1, RunID: id, TargetID: "cache-a", Kind: "uv_cache", StartedAt: now, SettledAt: now.Add(time.Second), Outcome: "completed"}
			raw, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			switch variant {
			case "directory":
				if err := root.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := syscall.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := root.WriteFile("source.json", raw, 0600); err != nil {
					t.Fatal(err)
				}
				if err := root.Symlink("source.json", name); err != nil {
					t.Fatal(err)
				}
			case "hardlink", "mode":
				if err := root.WriteFile(name, raw, 0600); err != nil {
					t.Fatal(err)
				}
				if variant == "hardlink" {
					if err := os.Link(path, filepath.Join(root.Name(), "other")); err != nil {
						t.Fatal(err)
					}
				} else if err := root.Chmod(name, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ReadJournalReceipt(root.Name(), id); err == nil || strings.Contains(err.Error(), "private-") || strings.Contains(err.Error(), root.Name()) {
				t.Fatal("unsafe file accepted or reflected", err)
			}
		})
	}
	root, _ := journalFixture(t)
	for _, id := range []string{"", "../pending", strings.Repeat("a", 31), strings.Repeat("A", 32)} {
		if _, err := ReadJournalReceipt(root.Name(), id); err != ErrJournalInput {
			t.Fatal("invalid selection accepted", err)
		}
	}
	if _, err := ReadJournalReceipt("", strings.Repeat("a", 32)); err != ErrJournalInput {
		t.Fatal(err)
	}
	if err := os.Chmod(root.Name(), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJournalReceipt(root.Name(), strings.Repeat("a", 32)); err != ErrJournalInput {
		t.Fatal("nonprivate root", err)
	}
}
