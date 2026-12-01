package housekeeping

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ReadJournalStatusWithLatestReceipt opt-in reads and validates every observed
// receipt in one explicit private journal. The result is a bounded,
// non-atomic observation: a writer can add a later receipt after the scan.
// It neither acquires a cleanup lock nor admits or settles cleanup.
func ReadJournalStatusWithLatestReceipt(path string) (JournalStatus, error) {
	return readJournalStatusWithReceipts(path, false)
}

// ReadJournalStatusWithReceipts opt-in validates and lists every observed
// settled receipt, bounded by journal capacity. It carries the same non-atomic
// observation and no-cleanup-authority limits as the latest-only variant.
func ReadJournalStatusWithReceipts(path string) (JournalStatus, error) {
	return readJournalStatusWithReceipts(path, true)
}

func readJournalStatusWithReceipts(path string, includeAll bool) (JournalStatus, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return JournalStatus{}, ErrJournalInput
	}
	before, err := os.Lstat(path)
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return JournalStatus{}, ErrJournalInput
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return JournalStatus{}, ErrJournalInput
	}
	result, readErr := inspectJournalWithReceipts(root, before, includeAll)
	closeErr := root.Close()
	if readErr != nil {
		return JournalStatus{}, readErr
	}
	if closeErr != nil {
		return JournalStatus{}, ErrJournalIO
	}
	return result, nil
}

func inspectJournalWithReceipts(root *os.Root, before os.FileInfo, includeAll bool) (JournalStatus, error) {
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(before, opened) {
		return JournalStatus{}, ErrJournalInput
	}
	status, err := InspectJournal(root)
	if err != nil {
		return JournalStatus{}, err
	}
	if !status.InventoryComplete || status.UnknownEntries != 0 {
		return JournalStatus{}, ErrJournalReceipt
	}
	dir, err := root.Open(".")
	if err != nil {
		return JournalStatus{}, ErrJournalIO
	}
	names, readErr := dir.Readdirnames(maxJournalReceipts + 2)
	closeErr := dir.Close()
	if (readErr != nil && readErr != io.EOF) || closeErr != nil {
		return JournalStatus{}, ErrJournalIO
	}
	if len(names) >= maxJournalReceipts+2 {
		return JournalStatus{}, ErrJournalReceipt
	}
	for _, name := range names {
		if name == "journal.lock" || name == "pending.json" {
			continue
		}
		if !journalReceiptName.MatchString(name) {
			return JournalStatus{}, ErrJournalReceipt
		}
		if status.ReceiptEntriesValidated >= maxJournalReceipts {
			return JournalStatus{}, ErrJournalReceipt
		}
		id := strings.TrimSuffix(strings.TrimPrefix(name, "run-"), ".json")
		receipt, err := readJournalReceipt(root, before, name, id)
		if err != nil {
			return JournalStatus{}, err
		}
		status.ReceiptEntriesValidated++
		if includeAll {
			status.ObservedReceipts = append(status.ObservedReceipts, receipt.Record)
		}
		if status.LatestObservedReceipt == nil || receipt.Record.SettledAt.After(status.LatestObservedReceipt.SettledAt) ||
			(receipt.Record.SettledAt.Equal(status.LatestObservedReceipt.SettledAt) && receipt.Record.RunID > status.LatestObservedReceipt.RunID) {
			copy := receipt.Record
			status.LatestObservedReceipt = &copy
		}
	}
	if includeAll {
		sort.Slice(status.ObservedReceipts, func(i, j int) bool {
			if status.ObservedReceipts[i].SettledAt.Equal(status.ObservedReceipts[j].SettledAt) {
				return status.ObservedReceipts[i].RunID < status.ObservedReceipts[j].RunID
			}
			return status.ObservedReceipts[i].SettledAt.Before(status.ObservedReceipts[j].SettledAt)
		})
	}
	status.Source = "journal_entries_and_validated_receipts"
	return status, nil
}
