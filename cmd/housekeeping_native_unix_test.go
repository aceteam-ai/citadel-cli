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

func TestHousekeepingPlanRootIdentityRejectsReplacement(t *testing.T) {
	base := t.TempDir()
	first, second := filepath.Join(base, "first"), filepath.Join(base, "second")
	for _, path := range []string{first, second} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Lstat(first)
	if err != nil {
		t.Fatal(err)
	}
	firstRoot, err := os.OpenRoot(first)
	if err != nil {
		t.Fatal(err)
	}
	defer firstRoot.Close()
	secondRoot, err := os.OpenRoot(second)
	if err != nil {
		t.Fatal(err)
	}
	defer secondRoot.Close()
	if !sameOpenedHousekeepingRoot(before, firstRoot) || !sameHousekeepingRootPath(first, before) {
		t.Fatal("selected root did not match its descriptor and path")
	}
	if sameOpenedHousekeepingRoot(before, secondRoot) || sameOpenedHousekeepingRoot(nil, firstRoot) {
		t.Fatal("replacement descriptor matched selected root")
	}
	if err := os.Rename(first, filepath.Join(base, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(second, first); err != nil {
		t.Fatal(err)
	}
	if !sameOpenedHousekeepingRoot(before, firstRoot) || sameHousekeepingRootPath(first, before) {
		t.Fatal("replaced selected path passed final identity check")
	}
}

func TestHousekeepingPlanReportsOldFilesWithinActiveRoot(t *testing.T) {
	root := t.TempDir()
	oldFile, newFile := filepath.Join(root, "old"), filepath.Join(root, "new")
	if err := os.WriteFile(oldFile, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newFile, []byte("fresh"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 1, 2, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)
	if err := os.Chtimes(oldFile, cutoff, cutoff); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(newFile, now, now); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(root, now, now); err != nil {
		t.Fatal(err)
	}
	command := newHousekeepingCommand(func() time.Time { return now })
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"plan", "--inspect-root", root, "--id", "fixture-cache", "--kind", "scratch", "--minimum-age-hours", "24"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var receipt housekeeping.Receipt
	if err := json.Unmarshal(output.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if len(receipt.Targets) != 1 || receipt.Targets[0].EstimatedBytes != 12 ||
		receipt.Targets[0].AgeEligibleFiles == nil || *receipt.Targets[0].AgeEligibleFiles != 1 ||
		receipt.Targets[0].AgeEligibleBytes == nil || *receipt.Targets[0].AgeEligibleBytes != 7 ||
		receipt.DeletionEnabled || receipt.FreedBytes != 0 || receipt.Targets[0].Decision != "skip" ||
		strings.Contains(output.String(), root) {
		t.Fatalf("unsafe age plan: %+v", receipt)
	}
}

func TestHousekeepingPlanPolicyFileIsBoundedAndAdvisory(t *testing.T) {
	base := t.TempDir()
	first, second := filepath.Join(base, "cache-a"), filepath.Join(base, "cache-b")
	for _, root := range []string{first, second} {
		if err := os.Mkdir(root, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "entry"), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	policyPath := filepath.Join(base, "policy.json")
	policy, err := json.Marshal(housekeeping.Policy{Version: 1, Targets: []housekeeping.PolicyTarget{
		{ID: "cache-a", Kind: "scratch", Root: first, MinimumAgeHours: 24, KeepFreeBytes: 1099511627776},
		{ID: "cache-b", Kind: "uv_cache", Root: second, MinimumAgeHours: 48, KeepFreeBytes: 1099511627776},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyPath, policy, 0600); err != nil {
		t.Fatal(err)
	}
	command := newHousekeepingCommand(time.Now)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"plan", "--policy-file", policyPath})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var receipt housekeeping.Receipt
	if err := json.Unmarshal(output.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Source != "explicit_policy_roots_metadata_only" || len(receipt.Targets) != 2 ||
		receipt.DeletionEnabled || receipt.FreedBytes != 0 ||
		receipt.Targets[0].EstimatedBytes != 7 || receipt.Targets[1].EstimatedBytes != 7 ||
		receipt.Targets[0].MinimumAgeHours != 24 || receipt.Targets[1].MinimumAgeHours != 48 ||
		strings.Contains(output.String(), base) {
		t.Fatalf("unsafe policy plan: %+v", receipt)
	}
	for _, root := range []string{first, second} {
		content, err := os.ReadFile(filepath.Join(root, "entry"))
		if err != nil || string(content) != "fixture" {
			t.Fatal("policy plan changed its fixture")
		}
	}
	command = newHousekeepingCommand(time.Now)
	command.SetOut(new(bytes.Buffer))
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"plan", "--policy-file", policyPath, "--inspect-root", first})
	if err := command.Execute(); err != housekeeping.ErrInput {
		t.Fatalf("accepted conflicting roots: %v", err)
	}
	brokenPath := filepath.Join(base, "broken.json")
	broken, err := json.Marshal(housekeeping.Policy{Version: 1, Targets: []housekeeping.PolicyTarget{
		{ID: "valid", Kind: "scratch", Root: first},
		{ID: "missing", Kind: "scratch", Root: filepath.Join(base, "absent")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(brokenPath, broken, 0600); err != nil {
		t.Fatal(err)
	}
	command = newHousekeepingCommand(time.Now)
	output.Reset()
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"plan", "--policy-file", brokenPath})
	if err := command.Execute(); err != housekeeping.ErrTreeRead || output.Len() != 0 {
		t.Fatalf("partial policy plan escaped: %v, %q", err, output.String())
	}
}

func TestHousekeepingPlanNodePolicyIsOptInAndAdvisory(t *testing.T) {
	nodeDir := t.TempDir()
	cacheRoot := t.TempDir()
	fixture := filepath.Join(cacheRoot, "entry")
	if err := os.WriteFile(fixture, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	prior := nodeConfigDirFn
	nodeConfigDirFn = func() string { return nodeDir }
	t.Cleanup(func() { nodeConfigDirFn = prior })

	newCommand := func(args ...string) (*bytes.Buffer, error) {
		command := newHousekeepingCommand(time.Now)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(new(bytes.Buffer))
		command.SetArgs(args)
		return &output, command.Execute()
	}

	output, err := newCommand("plan", "--node-policy")
	if err != housekeeping.ErrInput || output.Len() != 0 {
		t.Fatalf("absent node policy was accepted: %v, %q", err, output.String())
	}
	policyPath := housekeepingPolicyPath(nodeDir)
	if _, err := os.Lstat(filepath.Dir(policyPath)); !os.IsNotExist(err) {
		t.Fatalf("plan created node policy directory: %v", err)
	}
	if err := os.Mkdir(filepath.Dir(policyPath), 0700); err != nil {
		t.Fatal(err)
	}
	policy, err := json.Marshal(housekeeping.Policy{Version: 1, Targets: []housekeeping.PolicyTarget{
		{ID: "cache-a", Kind: "scratch", Root: cacheRoot, MinimumAgeHours: 24, KeepFreeBytes: 1099511627776},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyPath, policy, 0600); err != nil {
		t.Fatal(err)
	}
	output, err = newCommand("plan", "--node-policy")
	if err != nil {
		t.Fatal(err)
	}
	var receipt housekeeping.Receipt
	if err := json.Unmarshal(output.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Source != "node_policy_roots_metadata_only" || len(receipt.Targets) != 1 ||
		receipt.Targets[0].EstimatedBytes != 7 || receipt.DeletionEnabled || receipt.FreedBytes != 0 ||
		strings.Contains(output.String(), nodeDir) || strings.Contains(output.String(), cacheRoot) {
		t.Fatalf("unsafe node policy plan: %+v", receipt)
	}
	if content, err := os.ReadFile(fixture); err != nil || string(content) != "fixture" {
		t.Fatal("node policy plan changed its fixture")
	}
	for _, args := range [][]string{
		{"plan", "--node-policy", "--policy-file", policyPath},
		{"plan", "--node-policy", "--policy-file", ""},
		{"plan", "--node-policy", "--inspect-root", cacheRoot},
		{"plan", "--node-policy", "--minimum-age-hours", "24"},
	} {
		output, err := newCommand(args...)
		if err != housekeeping.ErrInput || output.Len() != 0 {
			t.Fatalf("accepted conflicting node policy flags: %v, %v, %q", args, err, output.String())
		}
	}
}

func TestHousekeepingPlanPolicyRefusesResolvedRootAlias(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "cache")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	aliasParent := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(base, aliasParent); err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(base, "policy.json")
	policy, err := json.Marshal(housekeeping.Policy{Version: 1, Targets: []housekeeping.PolicyTarget{
		{ID: "first", Kind: "scratch", Root: root},
		{ID: "second", Kind: "uv_cache", Root: filepath.Join(aliasParent, "cache")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(policyPath, policy, 0600); err != nil {
		t.Fatal(err)
	}
	command := newHousekeepingCommand(time.Now)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(new(bytes.Buffer))
	command.SetArgs([]string{"plan", "--policy-file", policyPath})
	if err := command.Execute(); err != housekeeping.ErrInput || output.Len() != 0 {
		t.Fatalf("accepted duplicate physical root: %v, %q", err, output.String())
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
	// The plan walks the whole tree, .git included. A commit can start git's
	// background auto-maintenance, which creates and removes files mid-walk and
	// makes the inspection fail with housekeeping_tree_read_failed (#2470).
	git("config", "gc.auto", "0")
	git("config", "maintenance.auto", "false")
	tracked := filepath.Join(root, "tracked")
	if err := os.WriteFile(tracked, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked")
	git("commit", "-m", "fixture")

	check := func(clean, pushed housekeeping.State) {
		t.Helper()
		waitForGitLocks(t, root)
		command := newHousekeepingCommand(time.Now)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetErr(new(bytes.Buffer))
		command.SetArgs([]string{"plan", "--inspect-root", root, "--id", "fixture-tree", "--kind", "worktree"})
		if err := command.Execute(); err != nil {
			t.Fatalf("%v (git lock files present now: %v)", err, gitLockFiles(root))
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

// gitLockFiles lists lock files under the fixture's .git directory. A lock is
// a git process still writing, whose temporary files can vanish while the plan
// walks the tree (#2470).
func gitLockFiles(root string) []string {
	var locks []string
	_ = filepath.WalkDir(filepath.Join(root, ".git"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && (strings.HasSuffix(path, ".lock") || entry.Name() == "gc.pid") {
			locks = append(locks, path)
		}
		return nil
	})
	return locks
}

// waitForGitLocks waits until no git process holds a lock in the fixture, so
// the inspection never races a git write that outlived its command.
func waitForGitLocks(t *testing.T, root string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		locks := gitLockFiles(root)
		if len(locks) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("git lock files did not clear: %v", locks)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
