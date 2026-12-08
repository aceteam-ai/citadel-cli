package housekeeping

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
)

var ErrJournalReceipt = errors.New("housekeeping_journal_receipt_invalid")

// JournalReceipt reports one recorded outcome, not current cleanup authority or
// independent evidence of freed allocation. Reads are non-atomic with writers.
type JournalReceipt struct {
	Version        int           `json:"version"`
	Source         string        `json:"source"`
	CleanupEnabled bool          `json:"cleanup_enabled"`
	Record         CleanupRecord `json:"record"`
}

// ReadJournalReceipt reads only the selected fixed-format receipt from an
// explicit existing private journal. It neither acquires a cleanup lock nor
// clears pending evidence. No default roots or cache scanning are involved.
func ReadJournalReceipt(path, id string) (JournalReceipt, error) {
	if len(id) != 32 {
		return JournalReceipt{}, ErrJournalInput
	}
	name := "run-" + id + ".json"
	if !journalReceiptName.MatchString(name) || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return JournalReceipt{}, ErrJournalInput
	}
	before, err := os.Lstat(path)
	if err != nil || !before.IsDir() || before.Mode()&os.ModeSymlink != 0 {
		return JournalReceipt{}, ErrJournalInput
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return JournalReceipt{}, ErrJournalInput
	}
	result, readErr := readJournalReceipt(root, before, name, id)
	closeErr := root.Close()
	if readErr != nil {
		return JournalReceipt{}, readErr
	}
	if closeErr != nil {
		return JournalReceipt{}, ErrJournalIO
	}
	return result, nil
}

func readJournalReceipt(root *os.Root, before os.FileInfo, name, id string) (JournalReceipt, error) {
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(before, opened) {
		return JournalReceipt{}, ErrJournalInput
	}
	if err := journalStatusRoot(root); err != nil {
		return JournalReceipt{}, err
	}
	f, err := openJournalReceipt(root, name)
	if err != nil {
		return JournalReceipt{}, err
	}
	initial, statErr := f.Stat()
	data, readErr := io.ReadAll(io.LimitReader(f, 4097))
	final, finalErr := f.Stat()
	entry, entryErr := root.Lstat(name)
	closeErr := f.Close()
	if statErr != nil || readErr != nil || finalErr != nil || entryErr != nil || closeErr != nil {
		return JournalReceipt{}, ErrJournalIO
	}
	if len(data) > 4096 || !journalStatusPrivateFile(final) || !journalStatusPrivateFile(entry) ||
		!os.SameFile(initial, final) || !os.SameFile(final, entry) || initial.Size() != final.Size() ||
		final.Size() != int64(len(data)) || !initial.ModTime().Equal(final.ModTime()) {
		return JournalReceipt{}, ErrJournalReceipt
	}
	// Reject duplicate, missing and unknown fields rather than silently using
	// the last spelling or accepting a zero-value measurement by omission.
	decoder := json.NewDecoder(bytes.NewReader(data))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return JournalReceipt{}, ErrJournalReceipt
	}
	seen := make(map[string]bool)
	for decoder.More() {
		key, err := decoder.Token()
		name, ok := key.(string)
		if err != nil || !ok || seen[name] || len(seen) >= 9 {
			return JournalReceipt{}, ErrJournalReceipt
		}
		switch name {
		case "version", "run_id", "target_id", "kind", "started_at", "settled_at", "outcome", "freed_bytes", "skip_reason":
		default:
			return JournalReceipt{}, ErrJournalReceipt
		}
		seen[name] = true
		var value json.RawMessage
		if decoder.Decode(&value) != nil || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return JournalReceipt{}, ErrJournalReceipt
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') ||
		(len(seen) != 8 && len(seen) != 9) || decoder.Decode(new(any)) != io.EOF {
		return JournalReceipt{}, ErrJournalReceipt
	}
	for _, required := range []string{"version", "run_id", "target_id", "kind", "started_at", "settled_at", "outcome", "freed_bytes"} {
		if !seen[required] {
			return JournalReceipt{}, ErrJournalReceipt
		}
	}
	decoder = json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var record CleanupRecord
	if decoder.Decode(&record) != nil || record.Version != 1 || record.RunID != id ||
		!targetID.MatchString(record.TargetID) || !journalKind(record.Kind) ||
		record.StartedAt.IsZero() || record.SettledAt.IsZero() || record.SettledAt.Before(record.StartedAt) {
		return JournalReceipt{}, ErrJournalReceipt
	}
	switch record.Outcome {
	case "completed":
		if seen["skip_reason"] {
			return JournalReceipt{}, ErrJournalReceipt
		}
	case "skipped":
		if !seen["skip_reason"] || !journalSkipReason(record.SkipReason) || record.FreedBytes != 0 {
			return JournalReceipt{}, ErrJournalReceipt
		}
	default:
		return JournalReceipt{}, ErrJournalReceipt
	}
	return JournalReceipt{Version: 1, Source: "recorded_cleanup_receipt", Record: record}, nil
}
