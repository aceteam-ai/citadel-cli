//go:build linux || darwin

package housekeeping

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestJournalStatusEmptyDoesNotInitialize(t *testing.T) {
	root, _ := journalFixture(t)
	got, err := ReadJournalStatus(root.Name())
	if err != nil || got.State != "uninitialized" || !got.InventoryComplete || got.CleanupEnabled || got.EntriesAtLeast != 0 {
		t.Fatalf("status: %+v %v", got, err)
	}
	dir, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil || len(names) != 0 {
		t.Fatal("status wrote journal", names, err)
	}
}

func TestJournalStatusCountsMetadataWithoutReadingOrReflectingEntries(t *testing.T) {
	root, _ := journalFixture(t)
	for name, data := range map[string]string{
		"journal.lock": "private-lock-content",
		"run-00000000000000000000000000000000.json": "not even JSON: private-receipt-content",
		"private-entry-name":                        "private-entry-content",
	} {
		if err := root.WriteFile(name, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A receipt-shaped FIFO must be counted as unknown without being opened.
	if err := syscall.Mkfifo(filepath.Join(root.Name(), "run-11111111111111111111111111111111.json"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink("private-entry-name", "run-22222222222222222222222222222222.json"); err != nil {
		t.Fatal(err)
	}
	got, err := InspectJournal(root)
	if err != nil || got.State != "attention_required" || got.EntriesAtLeast != 4 || got.ReceiptEntriesUnverified != 1 || got.UnknownEntries != 3 || !got.InventoryComplete {
		t.Fatalf("status: %+v %v", got, err)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), "private-") || strings.Contains(string(raw), "run-") || strings.Contains(string(raw), root.Name()) {
		t.Fatalf("metadata reflected entry data: %s %v", raw, err)
	}
	data, err := root.ReadFile("run-00000000000000000000000000000000.json")
	if err != nil || string(data) != "not even JSON: private-receipt-content" {
		t.Fatal("receipt changed", err)
	}
}

func TestJournalStatusCapacityAndPendingPrecedence(t *testing.T) {
	root, _ := journalFixture(t)
	if err := root.WriteFile("journal.lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	for i := range maxJournalReceipts + 20 {
		if err := root.WriteFile(fmt.Sprintf("entry-%04d", i), []byte("preserve"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := InspectJournal(root)
	if err != nil || got.State != "capacity_reached" || got.InventoryComplete || got.EntriesAtLeast < maxJournalReceipts || got.EntriesAtLeast > maxJournalReceipts+2 {
		t.Fatalf("bounded status: %+v %v", got, err)
	}
	// No content validity, age or entry type can make pending evidence expire.
	if err := root.Mkdir("pending.json", 0700); err != nil {
		t.Fatal(err)
	}
	got, err = InspectJournal(root)
	if err != nil || got.State != "unsettled" || !got.Pending || got.InventoryComplete {
		t.Fatalf("pending: %+v %v", got, err)
	}
	if info, err := root.Lstat("pending.json"); err != nil || !info.IsDir() {
		t.Fatal("pending changed", err)
	}
	data, err := root.ReadFile("entry-0000")
	if err != nil || string(data) != "preserve" {
		t.Fatal("prior entry changed", err)
	}
}

func TestJournalStatusReceiptMetadataMustBePrivateAndUnlinked(t *testing.T) {
	for _, variant := range []string{"mode", "hardlink", "directory"} {
		t.Run(variant, func(t *testing.T) {
			root, _ := journalFixture(t)
			const name = "run-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.json"
			if variant == "directory" {
				if err := root.Mkdir(name, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := root.WriteFile(name, []byte("private-content"), 0600); err != nil {
					t.Fatal(err)
				}
				if variant == "mode" {
					if err := root.Chmod(name, 0644); err != nil {
						t.Fatal(err)
					}
				} else if err := os.Link(filepath.Join(root.Name(), name), filepath.Join(root.Name(), "second-link")); err != nil {
					t.Fatal(err)
				}
			}
			got, err := InspectJournal(root)
			if err != nil || got.ReceiptEntriesUnverified != 0 || got.UnknownEntries == 0 || got.State != "attention_required" {
				t.Fatalf("%s: %+v %v", variant, got, err)
			}
		})
	}
}

func TestJournalStatusDuringLiveJournalDoesNotSettleOrAcquireLock(t *testing.T) {
	root, now := journalFixture(t)
	run, err := BeginCleanup(root, now, "cache-a", "uv_cache")
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	before, err := root.ReadFile("pending.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := InspectJournal(root)
	if err != nil || got.State != "unsettled" || !got.Pending {
		t.Fatalf("active: %+v %v", got, err)
	}
	after, err := root.ReadFile("pending.json")
	if err != nil || string(before) != string(after) {
		t.Fatal("pending changed", err)
	}
	if _, err := BeginCleanup(root, now, "cache-b", "uv_cache"); err != ErrJournalBusy {
		t.Fatal("status changed custody", err)
	}
}

func TestJournalStatusRefusesUnselectedOrNonprivateRoot(t *testing.T) {
	root, _ := journalFixture(t)
	link := filepath.Join(t.TempDir(), "linked-root")
	if err := os.Symlink(root.Name(), link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", ".", "relative", filepath.Join(root.Name(), "missing"), link} {
		if _, err := ReadJournalStatus(path); err != ErrJournalInput || strings.Contains(err.Error(), path+"missing") {
			t.Fatal("path accepted or reflected", err)
		}
	}
	if _, err := InspectJournal(nil); err != ErrJournalInput {
		t.Fatal(err)
	}
	if err := os.Chmod(root.Name(), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectJournal(root); err != ErrJournalInput {
		t.Fatal("nonprivate root accepted", err)
	}
}
