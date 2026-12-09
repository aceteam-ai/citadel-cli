//go:build linux || darwin

package housekeeping

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func journalFixture(t *testing.T) (*os.Root, time.Time) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root, time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
}

func readCleanupRecord(t *testing.T, root *os.Root, name string) CleanupRecord {
	t.Helper()
	data, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	var record CleanupRecord
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatal(err)
	}
	info, err := root.Lstat(name)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("non-private receipt")
	}
	return record
}

func TestCleanupJournalSettlesBeforeReentry(t *testing.T) {
	root, now := journalFixture(t)
	run, err := BeginCleanup(root, now, "cache-a", "go_build_cache")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Close() })
	pending := readCleanupRecord(t, root, "pending.json")
	data, err := root.ReadFile("pending.json")
	if err != nil || strings.Contains(string(data), `"settled_at"`) {
		t.Fatal("pending receipt includes a settlement timestamp", err)
	}
	if pending.Outcome != "pending" || pending.FreedBytes != 0 || pending.RunID == "" || !pending.SettledAt.IsZero() {
		t.Fatal(pending)
	}
	if _, err := BeginCleanup(root, now, "cache-b", "uv_cache"); err != ErrJournalBusy {
		t.Fatal("concurrent operation admitted", err)
	}
	if err := run.Settle(now.Add(time.Second), 2048); err != nil {
		t.Fatal(err)
	}
	final := readCleanupRecord(t, root, "run-"+pending.RunID+".json")
	if final.Outcome != "completed" || final.FreedBytes != 2048 || final.TargetID != "cache-a" || final.Kind != "go_build_cache" || !final.StartedAt.Equal(now) || !final.SettledAt.Equal(now.Add(time.Second)) {
		t.Fatal(final)
	}
	if _, err := root.Lstat("pending.json"); !os.IsNotExist(err) {
		t.Fatal("pending marker retained after settlement", err)
	}
	if _, err := BeginCleanup(root, now, "cache-b", "uv_cache"); err != ErrJournalBusy {
		t.Fatal("settlement released lock early", err)
	}
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := BeginCleanup(root, now, "cache-b", "uv_cache")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if next.record.RunID == pending.RunID {
		t.Fatal("run identity reused")
	}
	if err := run.Settle(now, 0); err != ErrJournalClosed {
		t.Fatal("old run settled next owner", err)
	}
}

func TestCleanupJournalRecordsFixedSkipReason(t *testing.T) {
	root, now := journalFixture(t)
	run, err := BeginCleanup(root, now, "cache-a", "uv_cache")
	if err != nil {
		t.Fatal(err)
	}
	defer run.Close()
	pendingBefore, err := root.ReadFile("pending.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"", "private/path", "unknown_reason"} {
		if err := run.Skip(now.Add(time.Second), reason); err != ErrJournalInput {
			t.Fatalf("accepted arbitrary skip reason: %v", err)
		}
	}
	pendingAfter, err := root.ReadFile("pending.json")
	if err != nil || string(pendingBefore) != string(pendingAfter) {
		t.Fatal("invalid skip changed pending hold", err)
	}
	if err := run.Skip(now.Add(time.Second), "open_handles_unknown"); err != nil {
		t.Fatal(err)
	}
	if err := run.Settle(now.Add(2*time.Second), 1); err != ErrJournalClosed {
		t.Fatal("settled skip allowed a second outcome", err)
	}
	receipt, err := ReadJournalReceipt(root.Name(), run.record.RunID)
	if err != nil || receipt.Record.Outcome != "skipped" || receipt.Record.SkipReason != "open_handles_unknown" || receipt.Record.FreedBytes != 0 {
		t.Fatalf("skip receipt missing: %+v %v", receipt, err)
	}
	status, err := ReadJournalStatusWithLatestReceipt(root.Name())
	if err != nil || status.LatestObservedReceipt == nil || status.LatestObservedReceipt.SkipReason != "open_handles_unknown" || status.Pending {
		t.Fatalf("skip not visible in status: %+v %v", status, err)
	}
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	if next, err := BeginCleanup(root, now.Add(2*time.Second), "cache-b", "scratch"); err != nil {
		t.Fatal("settled skip blocked next run", err)
	} else {
		_ = next.Close()
	}
}

func TestCleanupJournalCapacityBeforePendingCreation(t *testing.T) {
	if maxJournalReceipts != 256 {
		t.Fatal("receipt capacity changed without updating acceptance")
	}
	root, now := journalFixture(t)
	// Unknown entries consume capacity without being read, adopted or removed.
	// Preserve arbitrary bytes, rather than pretending these are valid receipts.
	for i := range maxJournalReceipts - 1 {
		if err := root.WriteFile(fmt.Sprintf("prior-%03d.json", i), []byte("preserve"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run, err := BeginCleanup(root, now, "cache-a", "uv_cache")
	if err != nil {
		t.Fatal("last capacity slot refused", err)
	}
	t.Cleanup(func() { _ = run.Close() })
	if err := run.Settle(now.Add(time.Second), 0); err != nil {
		t.Fatal(err)
	}
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if next, err := BeginCleanup(root, now, "cache-b", "uv_cache"); next != nil || err != ErrJournalFull {
			if next != nil {
				_ = next.Close()
			}
			t.Fatal("full journal admitted a new pending run", err)
		}
	}
	if _, err := root.Lstat("pending.json"); !os.IsNotExist(err) {
		t.Fatal("capacity refusal created a pending marker", err)
	}
	for i := range maxJournalReceipts - 1 {
		data, err := root.ReadFile(fmt.Sprintf("prior-%03d.json", i))
		if err != nil || string(data) != "preserve" {
			t.Fatal("capacity handling changed an existing entry", err)
		}
	}
	final := readCleanupRecord(t, root, "run-"+run.record.RunID+".json")
	if final.Outcome != "completed" || !final.SettledAt.Equal(now.Add(time.Second)) {
		t.Fatal("last receipt lost", final)
	}
}

func TestCleanupJournalCapacityNeverClearsInterruptedHold(t *testing.T) {
	root, now := journalFixture(t)
	for i := range maxJournalReceipts + 10 {
		if err := root.WriteFile(fmt.Sprintf("prior-%03d.json", i), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := root.WriteFile("pending.json", []byte("uncertain"), 0600); err != nil {
		t.Fatal(err)
	}
	if run, err := BeginCleanup(root, now, "cache-a", "uv_cache"); run != nil || err != ErrJournalHeld {
		t.Fatal("capacity obscured interrupted-run hold", err)
	}
	data, err := root.ReadFile("pending.json")
	if err != nil || string(data) != "uncertain" {
		t.Fatal("capacity handling changed interrupted evidence", err)
	}
}

func TestCleanupJournalCapacityCountsSpecialEntriesWithoutOpening(t *testing.T) {
	root, now := journalFixture(t)
	for i := range maxJournalReceipts {
		if err := syscall.Mkfifo(filepath.Join(root.Name(), fmt.Sprintf("prior-%03d", i)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if run, err := BeginCleanup(root, now, "cache-a", "uv_cache"); run != nil || err != ErrJournalFull {
		t.Fatal("special entries not charged to capacity", err)
	}
	if _, err := root.Lstat("pending.json"); !os.IsNotExist(err) {
		t.Fatal("capacity refusal wrote marker", err)
	}
}

func TestCleanupJournalInterruptedRunStaysHeldAfterRestart(t *testing.T) {
	root, now := journalFixture(t)
	run, err := BeginCleanup(root, now, "cache-a", "pnpm_store")
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	// A distinct open root models a replacement launcher, not an in-memory flag.
	reopened, err := root.OpenRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, err := BeginCleanup(reopened, now.Add(365*24*time.Hour), "cache-b", "uv_cache"); err != ErrJournalHeld {
		t.Fatal("old marker expired or was automatically recovered", err)
	}
	if readCleanupRecord(t, root, "pending.json").Outcome != "pending" {
		t.Fatal("abort falsely reported completion")
	}
	if err := run.Close(); err != nil {
		t.Fatal("close not idempotent", err)
	}
}

func TestCleanupJournalProcessExit(t *testing.T) {
	const key = "CITADEL_HOUSEKEEPING_JOURNAL_TEST"
	if dir := os.Getenv(key); dir != "" {
		root, err := os.OpenRoot(dir)
		if err != nil {
			os.Exit(2)
		}
		if _, err := BeginCleanup(root, time.Now(), "cache-a", "uv_cache"); err != nil {
			os.Exit(3)
		}
		// Deliberately exit without Close or Settle. Kernel lock release must
		// not erase the durable marker or imply child/handle settlement.
		os.Exit(0)
	}
	root, now := journalFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCleanupJournalProcessExit$")
	cmd.Env = append(os.Environ(), key+"="+root.Name())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fixture child: %v %s", err, out)
	}
	if _, err := BeginCleanup(root, now, "cache-b", "uv_cache"); err != ErrJournalHeld {
		t.Fatal("process death cleared durable hold", err)
	}
}

func TestCleanupJournalCorruptOrPartialMarkerIsNeverAdopted(t *testing.T) {
	for _, marker := range []string{"", "{", `{"outcome":"completed"}`, "fixture-private-content"} {
		t.Run(marker, func(t *testing.T) {
			root, now := journalFixture(t)
			if err := root.WriteFile("pending.json", []byte(marker), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := BeginCleanup(root, now, "cache-a", "uv_cache"); err != ErrJournalHeld {
				t.Fatal(err)
			}
			data, _ := root.ReadFile("pending.json")
			if string(data) != marker {
				t.Fatal("existing marker changed")
			}
		})
	}
}

func TestCleanupJournalSettlementFailureRetainsHold(t *testing.T) {
	for _, change := range []string{"marker", "receipt", "time"} {
		t.Run(change, func(t *testing.T) {
			root, now := journalFixture(t)
			run, err := BeginCleanup(root, now, "cache-a", "gradle_cache")
			if err != nil {
				t.Fatal(err)
			}
			settledAt := now
			switch change {
			case "marker":
				if err := root.WriteFile("pending.json", []byte("fixture-private-content"), 0600); err != nil {
					t.Fatal(err)
				}
			case "receipt":
				if err := root.WriteFile("run-"+run.record.RunID+".json", []byte("preserve"), 0600); err != nil {
					t.Fatal(err)
				}
			case "time":
				settledAt = now.Add(-time.Second)
			}
			if err := run.Settle(settledAt, 123); err == nil || strings.Contains(err.Error(), "fixture-private") {
				t.Fatal("settlement accepted or reflected content", err)
			}
			if err := run.Close(); err != nil {
				t.Fatal(err)
			}
			if _, err := BeginCleanup(root, now, "cache-a", "gradle_cache"); err != ErrJournalHeld {
				t.Fatal("failed settlement cleared hold", err)
			}
		})
	}
}

func TestCleanupJournalConcurrentBeginOnlyOneOwner(t *testing.T) {
	root, now := journalFixture(t)
	var wg sync.WaitGroup
	owners := make(chan *CleanupRun, 12)
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run, err := BeginCleanup(root, now, "cache-a", "uv_cache")
			if err == nil {
				owners <- run
			} else if err != ErrJournalBusy {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(owners)
	count := 0
	for run := range owners {
		count++
		_ = run.Close()
	}
	if count != 1 {
		t.Fatalf("owners=%d", count)
	}
}

func TestCleanupJournalRefusesProtectedAndMalformedTargets(t *testing.T) {
	root, now := journalFixture(t)
	for _, kind := range []string{"model_cache", "module_store", "data_directory", "container_images", "arbitrary", ""} {
		if _, err := BeginCleanup(root, now, "cache-a", kind); err != ErrJournalInput {
			t.Fatal(kind, err)
		}
	}
	for _, id := range []string{"", "../outside", "a/b", strings.Repeat("a", 65)} {
		if _, err := BeginCleanup(root, now, id, "uv_cache"); err != ErrJournalInput {
			t.Fatal(err)
		}
	}
	if _, err := BeginCleanup(nil, now, "a", "uv_cache"); err != ErrJournalInput {
		t.Fatal(err)
	}
	if _, err := BeginCleanup(root, time.Time{}, "a", "uv_cache"); err != ErrJournalInput {
		t.Fatal(err)
	}
	entries, err := root.Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer entries.Close()
	names, _ := entries.Readdirnames(-1)
	if len(names) != 0 {
		t.Fatal("invalid request wrote journal", names)
	}
}

func TestCleanupJournalRefusesNonPrivateOrLinkedLock(t *testing.T) {
	for _, variant := range []string{"directory", "permissions", "symlink", "hardlink", "file-mode", "fifo"} {
		t.Run(variant, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			switch variant {
			case "directory":
				err = root.Mkdir("journal.lock", 0700)
			case "permissions":
				err = os.Chmod(dir, 0755)
			case "symlink":
				err = root.Symlink("target", "journal.lock")
			case "hardlink":
				err = root.WriteFile("target", []byte("preserve"), 0600)
				if err == nil {
					err = os.Link(filepath.Join(dir, "target"), filepath.Join(dir, "journal.lock"))
				}
			case "file-mode":
				err = root.WriteFile("journal.lock", nil, 0644)
				if err == nil {
					err = root.Chmod("journal.lock", 0644)
				}
			case "fifo":
				err = syscall.Mkfifo(filepath.Join(dir, "journal.lock"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if run, err := BeginCleanup(root, time.Now(), "a", "uv_cache"); err == nil {
				_ = run.Close()
				t.Fatal("unsafe journal accepted")
			}
			if _, err := root.Lstat("pending.json"); !os.IsNotExist(err) {
				t.Fatal("unsafe journal wrote marker", err)
			}
		})
	}
}

func TestCleanupJournalClosedRootAndNilRun(t *testing.T) {
	root, now := journalFixture(t)
	_ = root.Close()
	if _, err := BeginCleanup(root, now, "a", "uv_cache"); err != ErrJournalInput {
		t.Fatal(err)
	}
	var run *CleanupRun
	if run.Settle(now, 0) != ErrJournalInput || run.Close() != nil {
		t.Fatal("nil run handling")
	}
}
