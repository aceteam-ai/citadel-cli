//go:build linux || darwin

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/housekeeping"
)

func housekeepingRunFixture(t *testing.T) (nodeDir, store string) {
	t.Helper()
	nodeDir = t.TempDir()
	store = filepath.Join(t.TempDir(), "uv-store")
	if err := os.Mkdir(store, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(nodeDir, "housekeeping"), 0700); err != nil {
		t.Fatal(err)
	}
	policy := `{"version":1,"targets":[{"id":"uv-a","kind":"uv_cache","root":"` + store + `","keep_free_bytes":1000}]}`
	if err := os.WriteFile(housekeepingPolicyPath(nodeDir), []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	prior, priorEuid := nodeConfigDirFn, housekeepingEuid
	nodeConfigDirFn = func() string { return nodeDir }
	housekeepingEuid = func() int { return 1000 }
	t.Cleanup(func() { nodeConfigDirFn, housekeepingEuid = prior, priorEuid })
	return nodeDir, store
}

func TestHousekeepingRunPrunesAndRecordsReceiptInStatus(t *testing.T) {
	nodeDir, store := housekeepingRunFixture(t)
	free := uint64(10)
	var calls [][]string
	env := housekeeping.NativePruneEnv{
		Now:         time.Now,
		LookPath:    func(name string) (string, error) { return "/fixture/bin/" + name, nil },
		OpenHandles: func(context.Context, string) housekeeping.State { return housekeeping.Unknown },
		Available:   func(string) (uint64, error) { return free, nil },
		CheckRoot:   func(string, string) error { return nil },
		Run: func(_ context.Context, path string, args []string) error {
			calls = append(calls, append([]string{path}, args...))
			free = 2000
			return nil
		},
	}
	command := newHousekeepingRunCommand(func() housekeeping.NativePruneEnv { return env })
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs(nil)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || strings.Join(calls[0], " ") != "/fixture/bin/uv cache prune --cache-dir "+store {
		t.Fatalf("unexpected tool calls: %v", calls)
	}
	var receipt housekeeping.NativePruneReceipt
	if err := json.Unmarshal(output.Bytes(), &receipt); err != nil || receipt.FreedBytes != 1990 ||
		len(receipt.Targets) != 1 || receipt.Targets[0].Outcome != "pruned" || strings.Contains(output.String(), store) {
		t.Fatalf("unexpected run receipt: %s", output.String())
	}
	info, err := os.Stat(housekeepingJournalPath(nodeDir))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatal("journal not created private")
	}

	status := newHousekeepingCommand(time.Now)
	output.Reset()
	status.SetOut(&output)
	status.SetErr(new(bytes.Buffer))
	status.SetArgs([]string{"status", "--latest-receipt"})
	if err := status.Execute(); err != nil {
		t.Fatal(err)
	}
	var observed housekeepingStatusOutput
	if err := json.Unmarshal(output.Bytes(), &observed); err != nil || observed.LatestObservedReceipt == nil ||
		observed.LatestObservedReceipt.FreedBytes != 1990 || observed.LatestObservedReceipt.TargetID != "uv-a" || observed.Pending {
		t.Fatalf("run receipt not visible in status: %s", output.String())
	}
}

func TestHousekeepingRunRefusesRootAndMissingPolicy(t *testing.T) {
	nodeDir, _ := housekeepingRunFixture(t)
	never := func() housekeeping.NativePruneEnv {
		t.Fatal("refused run reached the executor")
		return housekeeping.NativePruneEnv{}
	}
	housekeepingEuid = func() int { return 0 }
	command := newHousekeepingRunCommand(never)
	command.SetOut(new(bytes.Buffer))
	command.SetErr(new(bytes.Buffer))
	command.SetArgs(nil)
	if err := command.Execute(); err != errHousekeepingRunAsRoot {
		t.Fatalf("root run not refused: %v", err)
	}
	housekeepingEuid = func() int { return 1000 }
	if err := os.Remove(housekeepingPolicyPath(nodeDir)); err != nil {
		t.Fatal(err)
	}
	command = newHousekeepingRunCommand(never)
	command.SetOut(new(bytes.Buffer))
	command.SetErr(new(bytes.Buffer))
	command.SetArgs(nil)
	if err := command.Execute(); err != housekeeping.ErrInput {
		t.Fatalf("missing policy not refused: %v", err)
	}
	if _, err := os.Lstat(housekeepingJournalPath(nodeDir)); !os.IsNotExist(err) {
		t.Fatal("refused run created a journal")
	}
}
