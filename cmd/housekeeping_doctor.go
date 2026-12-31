package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/housekeeping"
)

// housekeepingDoctorStatus is a bounded projection of a private journal. It
// carries no filesystem path or random run ID. It is an observation, not proof
// of reclaimed allocation or authorization to start another cleanup run.
type housekeepingDoctorStatus struct {
	State        string                     `json:"state"`
	Pending      *bool                      `json:"pending,omitempty"`
	ReceiptCount *int                       `json:"receipt_count,omitempty"`
	Latest       *housekeepingDoctorReceipt `json:"latest_receipt,omitempty"`
}

type housekeepingDoctorReceipt struct {
	TargetID   string    `json:"target_id"`
	Kind       string    `json:"kind"`
	SettledAt  time.Time `json:"settled_at"`
	Outcome    string    `json:"outcome"`
	FreedBytes uint64    `json:"freed_bytes"`
	SkipReason string    `json:"skip_reason,omitempty"`
}

// housekeepingPolicyDoctorStatus reports only declaration health and size.
// Root paths and target aliases stay private to the node.
type housekeepingPolicyDoctorStatus struct {
	State       string `json:"state"`
	TargetCount *int   `json:"target_count,omitempty"`
}

func housekeepingDoctorFromPolicy(path string) *housekeepingPolicyDoctorStatus {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return &housekeepingPolicyDoctorStatus{State: "unavailable"}
	}
	file, err := openHousekeepingPolicy(path)
	if err != nil {
		return &housekeepingPolicyDoctorStatus{State: "unavailable"}
	}
	opened, statErr := file.Stat()
	if statErr != nil || !housekeepingPolicyTrusted(opened) || !os.SameFile(info, opened) {
		_ = file.Close()
		return &housekeepingPolicyDoctorStatus{State: "unavailable"}
	}
	policy, readErr := housekeeping.ReadPolicy(file)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return &housekeepingPolicyDoctorStatus{State: "unavailable"}
	}
	count := len(policy.Targets)
	return &housekeepingPolicyDoctorStatus{State: "declared", TargetCount: &count}
}

// housekeepingJournalPath is the reserved location for a future node-owned
// cleanup journal. It does not create the directory or enable cleanup.
func housekeepingJournalPath(nodeDir string) string {
	if !filepath.IsAbs(nodeDir) || filepath.Clean(nodeDir) != nodeDir {
		return ""
	}
	return filepath.Join(nodeDir, "housekeeping", "journal")
}

// housekeepingDoctorFromJournal omits an absent journal. Existing but invalid
// journals report unavailable without reflecting paths or error contents. The
// reader validates a bounded receipt set and never changes or clears holds.
func housekeepingDoctorFromJournal(path string) *housekeepingDoctorStatus {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return &housekeepingDoctorStatus{State: "unavailable"}
	}
	journal, err := housekeeping.ReadJournalStatusWithLatestReceipt(path)
	if err != nil {
		return &housekeepingDoctorStatus{State: "unavailable"}
	}
	pending, count := journal.Pending, journal.ReceiptEntriesValidated
	result := &housekeepingDoctorStatus{State: journal.State, Pending: &pending, ReceiptCount: &count}
	if record := journal.LatestObservedReceipt; record != nil {
		result.Latest = &housekeepingDoctorReceipt{
			TargetID: record.TargetID, Kind: record.Kind,
			SettledAt: record.SettledAt, Outcome: record.Outcome,
			FreedBytes: record.FreedBytes, SkipReason: record.SkipReason,
		}
	}
	return result
}
