//go:build linux

package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/housekeeping"
)

func TestHousekeepingPlanReportsHeldTargetWithoutClaimingAbsence(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "fixture")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	plan := func() (housekeeping.State, string) {
		t.Helper()
		now := time.Now()
		input, err := inspectHousekeepingRoot(t.Context(), now, root, "fixture", "scratch", 24, ^uint64(0))
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := housekeeping.Plan(now, input)
		if err != nil {
			t.Fatal(err)
		}
		return input.Targets[0].Observation.OpenHandles, receipt.Targets[0].Reason
	}
	if state, reason := plan(); state != housekeeping.Unknown || reason != "open_handles_unknown" {
		t.Fatalf("closed fixture: got %q, %q; want unknown", state, reason)
	}
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if state, reason := plan(); state != housekeeping.Yes || reason != "open_handles" {
		t.Fatalf("held fixture: got %q, %q; want open_handles", state, reason)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}
