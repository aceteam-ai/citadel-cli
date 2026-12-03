package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/housekeeping"
	"github.com/spf13/cobra"
)

func TestHousekeepingStatusFromRootHasNoNodeStartupOrWrites(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("native private journal reader is unsupported")
	}
	prior := nodeConfigDirFn
	nodeConfigDirFn = func() string { t.Fatal("status reached node configuration"); return "" }
	t.Cleanup(func() { nodeConfigDirFn = prior })
	t.Setenv(envProfile, "")
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	command := &cobra.Command{Use: "citadel", PersistentPreRun: rootCmd.PersistentPreRun}
	command.AddCommand(newHousekeepingCommand(time.Now))
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"housekeeping", "status", "--journal-dir", dir})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var status housekeeping.JournalStatus
	if err := json.Unmarshal(output.Bytes(), &status); err != nil || status.State != "uninitialized" || status.CleanupEnabled || status.Source != "journal_entry_metadata_only" {
		t.Fatalf("status: %+v %v", status, err)
	}
	if strings.Contains(output.String(), dir) {
		t.Fatal("status contains selected path")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatal("status created entries", err)
	}
}

func TestHousekeepingStatusInvalidSelectionHidesFailures(t *testing.T) {
	for _, args := range [][]string{{"status", "--journal-dir", "private-relative-path"}, {"status", "extra"}} {
		command := newHousekeepingCommand(time.Now)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(&output)
		command.SetArgs(args)
		if err := command.Execute(); err == nil || strings.Contains(err.Error(), "private-relative-path") || strings.Contains(output.String(), "private-relative-path") {
			t.Fatal("invalid selection accepted or reflected", err)
		}
	}
}

func TestHousekeepingStatusUsesNodeJournalWithoutCreatingIt(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("native private journal reader is unsupported")
	}
	nodeDir := t.TempDir()
	prior := nodeConfigDirFn
	nodeConfigDirFn = func() string { return nodeDir }
	t.Cleanup(func() { nodeConfigDirFn = prior })
	path := housekeepingJournalPath(nodeDir)
	command := newHousekeepingCommand(time.Now)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"status", "--latest-receipt"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var status housekeeping.JournalStatus
	if err := json.Unmarshal(output.Bytes(), &status); err != nil || status.State != "absent" ||
		status.Source != "node_journal_absent" || status.CleanupEnabled || strings.Contains(output.String(), nodeDir) {
		t.Fatalf("absent node journal status: %+v %v", status, err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("status created a node journal", err)
	}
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
	command = newHousekeepingCommand(time.Now)
	output.Reset()
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"status", "--latest-receipt"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(output.Bytes(), &status); err != nil || status.State != "observed" ||
		status.LatestObservedReceipt == nil || status.LatestObservedReceipt.FreedBytes != 42 ||
		strings.Contains(output.String(), nodeDir) {
		t.Fatalf("node journal receipt status: %+v %v", status, err)
	}
}

func TestHousekeepingStatusReportsNodePolicyHealth(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("native private journal reader is unsupported")
	}
	nodeDir := t.TempDir()
	prior := nodeConfigDirFn
	nodeConfigDirFn = func() string { return nodeDir }
	t.Cleanup(func() { nodeConfigDirFn = prior })
	readStatus := func() (housekeepingStatusOutput, string) {
		command := newHousekeepingCommand(time.Now)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(new(bytes.Buffer))
		command.SetArgs([]string{"status"})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		var status housekeepingStatusOutput
		if err := json.Unmarshal(output.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		return status, output.String()
	}
	status, raw := readStatus()
	if status.State != "absent" || status.Policy != nil || strings.Contains(raw, nodeDir) {
		t.Fatalf("absent node policy status: %+v", status)
	}
	policyPath := housekeepingPolicyPath(nodeDir)
	if _, err := os.Lstat(filepath.Dir(policyPath)); !os.IsNotExist(err) {
		t.Fatalf("status created housekeeping directory: %v", err)
	}
	if err := os.Mkdir(filepath.Dir(policyPath), 0700); err != nil {
		t.Fatal(err)
	}
	cacheRoot := t.TempDir()
	policy, err := json.Marshal(housekeeping.Policy{Version: 1, Targets: []housekeeping.PolicyTarget{
		{ID: "cache-a", Kind: "scratch", Root: cacheRoot},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyPath, policy, 0600); err != nil {
		t.Fatal(err)
	}
	status, raw = readStatus()
	if status.State != "absent" || status.Policy == nil || status.Policy.State != "declared" ||
		status.Policy.TargetCount == nil || *status.Policy.TargetCount != 1 ||
		strings.Contains(raw, nodeDir) || strings.Contains(raw, cacheRoot) || strings.Contains(raw, "cache-a") {
		t.Fatalf("declared node policy status: %+v", status)
	}
	if err := os.WriteFile(policyPath, []byte(`{"version":1,"targets":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	status, raw = readStatus()
	if status.State != "absent" || status.Policy == nil || status.Policy.State != "unavailable" ||
		status.Policy.TargetCount != nil || strings.Contains(raw, nodeDir) {
		t.Fatalf("invalid node policy status: %+v", status)
	}
}

func TestHousekeepingStatusLatestReceiptFlag(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("native private journal reader is unsupported")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	run, err := housekeeping.BeginCleanup(root, now, "fixture-cache", "uv_cache")
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Settle(now.Add(time.Minute), 42); err != nil {
		t.Fatal(err)
	}
	if err := run.Close(); err != nil {
		t.Fatal(err)
	}
	command := newHousekeepingCommand(time.Now)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"status", "--journal-dir", dir, "--latest-receipt"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var status housekeeping.JournalStatus
	if err := json.Unmarshal(output.Bytes(), &status); err != nil || status.LatestObservedReceipt == nil ||
		status.LatestObservedReceipt.TargetID != "fixture-cache" || status.LatestObservedReceipt.FreedBytes != 42 ||
		strings.Contains(output.String(), dir) {
		t.Fatalf("latest receipt status: %+v %v", status, err)
	}
	command = newHousekeepingCommand(time.Now)
	output.Reset()
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"status", "--journal-dir", dir, "--receipts"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(output.Bytes(), &status); err != nil || len(status.ObservedReceipts) != 1 ||
		status.ObservedReceipts[0].FreedBytes != 42 {
		t.Fatalf("receipt history status: %+v %v", status, err)
	}
	command = newHousekeepingCommand(time.Now)
	command.SetOut(new(bytes.Buffer))
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"status", "--journal-dir", dir, "--receipts", "--latest-receipt"})
	if err := command.Execute(); err == nil {
		t.Fatal("accepted both receipt projections")
	}
}

func TestHousekeepingStatusOutputFailureIsSanitized(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("native private journal reader is unsupported")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	command := newHousekeepingCommand(time.Now)
	command.SetArgs([]string{"status", "--journal-dir", dir})
	command.SetOut(housekeepingFailWriter{})
	command.SetErr(new(bytes.Buffer))
	if err := command.Execute(); err == nil || err.Error() != "housekeeping_output_failed" {
		t.Fatal(err)
	}
}
