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
)

func TestHousekeepingPlanExplicitRootIsAdvisory(t *testing.T) {
	root := t.TempDir()
	fixture := filepath.Join(root, "old-cache-entry")
	if err := os.WriteFile(fixture, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	command := newHousekeepingCommand(time.Now)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"plan", "--inspect-root", root, "--id", "fixture-cache", "--kind", "scratch"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var receipt housekeeping.Receipt
	if err := json.Unmarshal(output.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Source != "explicit_root_metadata_only" || receipt.DeletionEnabled || receipt.FreedBytes != 0 ||
		len(receipt.Targets) != 1 || receipt.Targets[0].EstimatedBytes != uint64(len(before)) ||
		receipt.Targets[0].AvailableBytes == nil || receipt.Targets[0].Decision != "skip" || strings.Contains(output.String(), root) {
		t.Fatalf("unsafe or unbounded native plan: %+v", receipt)
	}
	after, err := os.ReadFile(fixture)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("native plan changed its fixture")
	}
}

func TestHousekeepingPlanExplicitRootRefusesInvalidPathsAndKinds(t *testing.T) {
	root := t.TempDir()
	link := filepath.Join(t.TempDir(), "linked-root")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"plan", "--inspect-root", "relative", "--id", "fixture", "--kind", "scratch"},
		{"plan", "--inspect-root", link, "--id", "fixture", "--kind", "scratch"},
		{"plan", "--inspect-root", root, "--id", "fixture", "--kind", "model_cache"},
		{"plan", "--inspect-root", root, "--id", "bad/id", "--kind", "scratch"},
	} {
		command := newHousekeepingCommand(time.Now)
		command.SetArgs(args)
		command.SetOut(new(bytes.Buffer))
		command.SetErr(new(bytes.Buffer))
		if err := command.Execute(); err == nil {
			t.Fatalf("accepted invalid request: %v", args)
		}
	}
}
