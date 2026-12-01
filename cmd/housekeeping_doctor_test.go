//go:build linux || darwin

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/housekeeping"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

func TestHousekeepingDoctorShowsValidatedReceiptAndPendingHold(t *testing.T) {
	nodeDir := t.TempDir()
	path := housekeepingJournalPath(nodeDir)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	run, err := housekeeping.BeginCleanup(root, now, "fixture-cache", "uv_cache")
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Settle(now.Add(time.Second), 42); err != nil {
		t.Fatal(err)
	}
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	got := housekeepingDoctorFromJournal(path)
	if got == nil || got.State != "observed" || got.Pending == nil || *got.Pending ||
		got.ReceiptCount == nil || *got.ReceiptCount != 1 ||
		got.Latest == nil || got.Latest.TargetID != "fixture-cache" || got.Latest.Kind != "uv_cache" ||
		got.Latest.Outcome != "completed" || got.Latest.FreedBytes != 42 {
		t.Fatalf("settled journal summary: %+v", got)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), path) || strings.Contains(string(raw), "run_id") {
		t.Fatalf("summary exposed private journal data: %s, %v", raw, err)
	}
	after, err := os.ReadDir(path)
	if err != nil || len(after) != len(before) {
		t.Fatal("doctor changed journal entries", err)
	}
	pending, err := housekeeping.BeginCleanup(root, now.Add(time.Minute), "fixture-cache", "uv_cache")
	if err != nil {
		t.Fatal(err)
	}
	if err := pending.Close(); err != nil {
		t.Fatal(err)
	}
	got = housekeepingDoctorFromJournal(path)
	if got == nil || got.State != "unsettled" || got.Pending == nil || !*got.Pending ||
		got.ReceiptCount == nil || *got.ReceiptCount != 1 ||
		got.Latest == nil || got.Latest.FreedBytes != 42 {
		t.Fatalf("pending hold or earlier receipt lost: %+v", got)
	}
	providers := buildAgentProviders(context.Background(), agentProviderDeps{
		state: worker.NewWorkerState(), housekeepingJournalDir: path,
	})
	doctor, ok := providers.Doctor().(map[string]any)
	if !ok {
		t.Fatal("doctor did not return its expected response")
	}
	projected, ok := doctor["housekeeping"].(*housekeepingDoctorStatus)
	if !ok || projected.State != "unsettled" || projected.Latest == nil || projected.Latest.FreedBytes != 42 {
		t.Fatalf("live doctor omitted journal status: %+v", doctor["housekeeping"])
	}
	if _, err := os.Lstat(filepath.Join(path, "pending.json")); err != nil {
		t.Fatal("doctor cleared pending hold", err)
	}
}

func TestHousekeepingDoctorOmitsAbsentAndRedactsInvalidJournal(t *testing.T) {
	nodeDir := t.TempDir()
	path := housekeepingJournalPath(nodeDir)
	if got := housekeepingDoctorFromJournal(path); got != nil {
		t.Fatalf("absent journal was advertised: %+v", got)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nodeDir, path); err != nil {
		t.Fatal(err)
	}
	got := housekeepingDoctorFromJournal(path)
	if got == nil || got.State != "unavailable" || got.Pending != nil || got.ReceiptCount != nil || got.Latest != nil {
		t.Fatalf("invalid journal was trusted: %+v", got)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), nodeDir) {
		t.Fatalf("invalid journal leaked a path: %s, %v", raw, err)
	}
	if housekeepingJournalPath("relative") != "" || housekeepingJournalPath(nodeDir+"/..") != "" {
		t.Fatal("accepted noncanonical journal base")
	}
}
