//go:build linux || darwin

package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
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
	command.SetArgs([]string{"plan", "--inspect-root", root, "--id", "fixture-cache", "--kind", "scratch", "--minimum-age-hours", "24", "--keep-free-bytes", "1099511627776"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var receipt housekeeping.Receipt
	if err := json.Unmarshal(output.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Source != "explicit_root_metadata_only" || receipt.DeletionEnabled || receipt.FreedBytes != 0 ||
		len(receipt.Targets) != 1 || receipt.Targets[0].EstimatedBytes != uint64(len(before)) ||
		receipt.Targets[0].AvailableBytes == nil || receipt.Targets[0].Decision != "skip" ||
		receipt.Targets[0].MinimumAgeHours != 24 || receipt.Targets[0].KeepFreeBytes != 1099511627776 ||
		strings.Contains(output.String(), root) {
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
		{"plan", "--inspect-root", root, "--id", "fixture", "--kind", "scratch", "--minimum-age-hours", "-1"},
		{"plan", "--inspect-root", root, "--id", "fixture", "--kind", "scratch", "--minimum-age-hours", "8761"},
	} {
		command := newHousekeepingCommand(time.Now)
		command.SetArgs(args)
		command.SetOut(new(bytes.Buffer))
		command.SetErr(new(bytes.Buffer))
		if err := command.Execute(); err == nil {
			t.Fatalf("accepted invalid request: %v", args)
		}
	}
	command := newHousekeepingCommand(time.Now)
	command.SetIn(strings.NewReader(`{"version":1,"targets":[]}`))
	command.SetArgs([]string{"plan", "--minimum-age-hours", "24"})
	command.SetOut(new(bytes.Buffer))
	command.SetErr(new(bytes.Buffer))
	if err := command.Execute(); err == nil {
		t.Fatal("accepted native-only policy with supplied metadata")
	}
}

func TestHousekeepingPlanExplicitWorktreeReportsLocalSafetyEvidence(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_TERMINAL_PROMPT=0")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fixture git command failed: %v: %s", err, output)
		}
	}
	git("init", "--initial-branch=main")
	git("config", "user.name", "Fixture")
	git("config", "user.email", "fixture@example.invalid")
	git("config", "commit.gpgsign", "false")
	tracked := filepath.Join(root, "tracked")
	if err := os.WriteFile(tracked, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked")
	git("commit", "-m", "fixture")

	check := func(clean, pushed housekeeping.State) {
		t.Helper()
		command := newHousekeepingCommand(time.Now)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(new(bytes.Buffer))
		command.SetArgs([]string{"plan", "--inspect-root", root, "--id", "fixture-tree", "--kind", "worktree"})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		var receipt housekeeping.Receipt
		if err := json.Unmarshal(output.Bytes(), &receipt); err != nil {
			t.Fatal(err)
		}
		if len(receipt.Targets) != 1 || receipt.Targets[0].WorktreeClean != clean ||
			receipt.Targets[0].FullyPushed != pushed || receipt.Targets[0].Decision != "skip" ||
			receipt.DeletionEnabled || receipt.FreedBytes != 0 || strings.Contains(output.String(), root) {
			t.Fatalf("unsafe native worktree plan: %+v", receipt)
		}
	}
	check(housekeeping.Yes, housekeeping.No)
	if err := os.WriteFile(tracked, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	check(housekeeping.No, housekeeping.Unknown)
	content, err := os.ReadFile(tracked)
	if err != nil || string(content) != "modified" {
		t.Fatal("native worktree plan changed its fixture")
	}
}
