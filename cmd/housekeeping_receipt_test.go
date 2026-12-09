//go:build linux || darwin

package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/housekeeping"
	"github.com/spf13/cobra"
)

func TestHousekeepingReceiptOfflineFromRoot(t *testing.T) {
	prior := nodeConfigDirFn
	nodeConfigDirFn = func() string { t.Fatal("receipt reached node config"); return "" }
	t.Cleanup(func() { nodeConfigDirFn = prior })
	t.Setenv(envProfile, "")
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 32)
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	record := housekeeping.CleanupRecord{Version: 1, RunID: id, TargetID: "fixture-cache", Kind: "uv_cache", StartedAt: now, SettledAt: now.Add(time.Second), Outcome: "completed", FreedBytes: 42}
	raw, _ := json.Marshal(record)
	if err := os.WriteFile(filepath.Join(root, "run-"+id+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	command := &cobra.Command{Use: "citadel", PersistentPreRun: rootCmd.PersistentPreRun}
	command.AddCommand(newHousekeepingCommand(time.Now))
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs([]string{"housekeeping", "receipt", id, "--journal-dir", root})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var got housekeeping.JournalReceipt
	if json.Unmarshal(output.Bytes(), &got) != nil || got.Record.FreedBytes != 42 || got.CleanupEnabled || strings.Contains(output.String(), root) {
		t.Fatal("invalid or reflected receipt output", output.String())
	}
	command.SetOut(housekeepingFailWriter{})
	command.SetErr(new(bytes.Buffer))
	if err := command.Execute(); err == nil || err.Error() != "housekeeping_output_failed" {
		t.Fatal("output failure lost or reflected", err)
	}
}

func TestHousekeepingReceiptRefusesWithoutPartialOutput(t *testing.T) {
	for _, args := range [][]string{{"receipt"}, {"receipt", "private-id"}, {"receipt", strings.Repeat("a", 32)}, {"receipt", strings.Repeat("a", 32), "--journal-dir", "/private-missing-root"}} {
		command := newHousekeepingCommand(time.Now)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(new(bytes.Buffer))
		command.SetArgs(args)
		if err := command.Execute(); err == nil || output.Len() != 0 || strings.Contains(err.Error(), "private-") {
			t.Fatal("refusal missing or leaked", err, output.String())
		}
	}
}
