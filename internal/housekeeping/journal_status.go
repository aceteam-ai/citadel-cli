package housekeeping

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
)

// JournalStatus is a bounded, non-atomic observation, never cleanup admission
// or independent proof of freed allocation. The default projection excludes
// entry names and file contents; opt-in readers populate validated records
// from their observed scan.
type JournalStatus struct {
	Version                  int             `json:"version"`
	Source                   string          `json:"source"`
	State                    string          `json:"state"`
	CleanupEnabled           bool            `json:"cleanup_enabled"`
	Capacity                 int             `json:"capacity"`
	EntriesAtLeast           int             `json:"entries_at_least"`
	ReceiptEntriesUnverified int             `json:"receipt_entries_unverified"`
	ReceiptEntriesValidated  int             `json:"receipt_entries_validated,omitempty"`
	UnknownEntries           int             `json:"unknown_entries"`
	Pending                  bool            `json:"pending"`
	InventoryComplete        bool            `json:"inventory_complete"`
	LatestObservedReceipt    *CleanupRecord  `json:"latest_observed_receipt,omitempty"`
	ObservedReceipts         []CleanupRecord `json:"observed_receipts,omitempty"`
}

var journalReceiptName = regexp.MustCompile(`^run-[0-9a-f]{32}\.json$`)

// ReadJournalStatus requires an explicit absolute existing directory. It never
// discovers a cache, selects a default journal or creates the supplied path.
func ReadJournalStatus(path string) (JournalStatus, error) {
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
	opened, statErr := root.Stat(".")
	if statErr != nil || !os.SameFile(before, opened) {
		_ = root.Close()
		return JournalStatus{}, ErrJournalInput
	}
	out, inspectErr := InspectJournal(root)
	closeErr := root.Close()
	if inspectErr != nil {
		return JournalStatus{}, inspectErr
	}
	if closeErr != nil {
		return JournalStatus{}, ErrJournalIO
	}
	return out, nil
}

// InspectJournal reads directory-entry metadata only from an existing supplied
// private root. It creates no lock, pending marker or receipt; it does not open
// entry contents, follow entry symlinks, settle runs or enable cleanup. Writers
// can change the directory during this observation; callers cannot admit work
// based on this status. BeginCleanup remains the admission boundary.
func InspectJournal(root *os.Root) (JournalStatus, error) {
	if root == nil {
		return JournalStatus{}, ErrJournalInput
	}
	if err := journalStatusRoot(root); err != nil {
		return JournalStatus{}, err
	}
	out := JournalStatus{Version: 1, Source: "journal_entry_metadata_only", State: "observed", Capacity: maxJournalReceipts}
	// Look for pending directly even when a large directory's bounded listing
	// would not reach it. Any entry of this name retains the interrupted hold.
	if _, err := root.Lstat("pending.json"); err == nil {
		out.Pending = true
	} else if !os.IsNotExist(err) {
		return JournalStatus{}, ErrJournalIO
	}
	dir, err := root.Open(".")
	if err != nil {
		return JournalStatus{}, ErrJournalIO
	}
	const limit = maxJournalReceipts + 2
	names, readErr := dir.Readdirnames(limit)
	closeErr := dir.Close()
	if (readErr != nil && readErr != io.EOF) || closeErr != nil {
		return JournalStatus{}, ErrJournalIO
	}
	out.InventoryComplete = len(names) < limit
	privateLock := false
	for _, name := range names {
		entry, err := root.Lstat(name)
		if err != nil {
			return JournalStatus{}, ErrJournalIO
		}
		if name == "journal.lock" && journalStatusPrivateFile(entry) {
			privateLock = true
			continue
		}
		out.EntriesAtLeast++
		switch {
		case name == "pending.json":
			out.Pending = true
		case journalReceiptName.MatchString(name) && journalStatusPrivateFile(entry):
			out.ReceiptEntriesUnverified++
		default:
			out.UnknownEntries++
		}
	}
	switch {
	case out.Pending:
		out.State = "unsettled"
	case out.EntriesAtLeast >= maxJournalReceipts:
		out.State = "capacity_reached"
	case !privateLock && out.EntriesAtLeast == 0 && out.InventoryComplete:
		out.State = "uninitialized"
	case !privateLock || out.UnknownEntries > 0 || !out.InventoryComplete:
		out.State = "attention_required"
	}
	return out, nil
}
