//go:build linux || darwin

package housekeeping

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

type fakePrune struct {
	free    map[string]uint64
	after   uint64
	handles State
	runErr  error
	calls   [][]string
}

func (f *fakePrune) env(now time.Time) NativePruneEnv {
	return NativePruneEnv{
		Now:      func() time.Time { return now },
		LookPath: func(name string) (string, error) { return "/fixture/bin/" + name, nil },
		Run: func(_ context.Context, path string, args []string) error {
			f.calls = append(f.calls, append([]string{path}, args...))
			if f.runErr == nil {
				for root := range f.free {
					f.free[root] = f.after
				}
			}
			return f.runErr
		},
		OpenHandles: func(context.Context, string) State { return f.handles },
		Available: func(root string) (uint64, error) {
			free, ok := f.free[root]
			if !ok {
				return 0, ErrSpaceRead
			}
			return free, nil
		},
		CheckRoot: checkNativePruneRoot,
	}
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestNativePruneRunsToolBelowThresholdAndSettlesMeasuredBytes(t *testing.T) {
	journal, now := journalFixture(t)
	uvRoot, pnpmRoot := storeFixture(t, "uv_cache"), storeFixture(t, "pnpm_store")
	fake := &fakePrune{free: map[string]uint64{uvRoot: 100, pnpmRoot: 100}, after: 600, handles: Unknown}
	policy := Policy{Version: 1, Targets: []PolicyTarget{
		{ID: "uv-a", Kind: "uv_cache", Root: uvRoot, KeepFreeBytes: 500},
		{ID: "pnpm-a", Kind: "pnpm_store", Root: pnpmRoot, KeepFreeBytes: 1000},
	}}
	receipt, err := RunNativePrune(context.Background(), journal, policy, fake.env(now))
	if err != nil {
		t.Fatal(err)
	}
	// Both roots share one simulated filesystem. pnpm runs first (alias
	// order) and lifts free space to 600, so the guard is rechecked and the
	// uv target, whose threshold is 500, is no longer pruned.
	want := [][]string{{"/fixture/bin/pnpm", "store", "prune", "--store-dir", pnpmRoot}}
	if !reflect.DeepEqual(fake.calls, want) {
		t.Fatalf("unexpected tool calls: %v", fake.calls)
	}
	if len(receipt.Targets) != 2 || receipt.Mode != "native_prune" || receipt.FreedBytes != 500 ||
		receipt.Targets[0].Outcome != "pruned" || receipt.Targets[0].FreedBytes != 500 || receipt.Targets[0].RunID == "" ||
		*receipt.Targets[0].AvailableAfterBytes != 600 ||
		receipt.Targets[1].Outcome != "skipped" || receipt.Targets[1].Reason != "free_space_sufficient" {
		t.Fatalf("unexpected receipt: %+v", receipt)
	}
	status, err := ReadJournalStatusWithReceipts(journalPath(t, journal))
	if err != nil || status.Pending || status.ReceiptEntriesValidated != len(fake.calls) {
		t.Fatalf("journal not settled: %+v %v", status, err)
	}
	for _, record := range status.ObservedReceipts {
		if record.Outcome != "completed" {
			t.Fatalf("unexpected journal record: %+v", record)
		}
	}
}

func TestNativePruneGuardSkipsWithoutRunningOrJournaling(t *testing.T) {
	journal, now := journalFixture(t)
	root := storeFixture(t, "uv_cache")
	cases := []struct {
		name    string
		target  PolicyTarget
		free    map[string]uint64
		handles State
		look    bool
		reason  string
	}{
		{"above threshold", PolicyTarget{ID: "uv-a", Kind: "uv_cache", Root: root, KeepFreeBytes: 10}, map[string]uint64{root: 10}, No, true, "free_space_sufficient"},
		{"default threshold", PolicyTarget{ID: "uv-a", Kind: "uv_cache", Root: root}, map[string]uint64{root: DefaultKeepFreeBytes}, No, true, "free_space_sufficient"},
		{"free space unknown", PolicyTarget{ID: "uv-a", Kind: "uv_cache", Root: root, KeepFreeBytes: 10}, map[string]uint64{}, No, true, "free_space_unknown"},
		{"open handle", PolicyTarget{ID: "uv-a", Kind: "uv_cache", Root: root, KeepFreeBytes: 10}, map[string]uint64{root: 1}, Yes, true, "open_handles"},
		{"tool missing", PolicyTarget{ID: "uv-a", Kind: "uv_cache", Root: root, KeepFreeBytes: 10}, map[string]uint64{root: 1}, No, false, "native_tool_missing"},
		{"go cache unsupported", PolicyTarget{ID: "go-a", Kind: "go_build_cache", Root: root, KeepFreeBytes: 10}, map[string]uint64{root: 1}, No, true, "native_prune_unsupported"},
		{"worktree unsupported", PolicyTarget{ID: "wt-a", Kind: "worktree", Root: root, KeepFreeBytes: 10}, map[string]uint64{root: 1}, No, true, "native_prune_unsupported"},
		{"scratch unsupported", PolicyTarget{ID: "scratch-a", Kind: "scratch", Root: root, KeepFreeBytes: 10}, map[string]uint64{root: 1}, No, true, "native_prune_unsupported"},
		{"missing root", PolicyTarget{ID: "uv-a", Kind: "uv_cache", Root: filepath.Join(root, "absent"), KeepFreeBytes: 10}, map[string]uint64{}, No, true, "target_missing"},
	}
	for _, tc := range cases {
		fake := &fakePrune{free: tc.free, handles: tc.handles}
		env := fake.env(now)
		if !tc.look {
			env.LookPath = func(string) (string, error) { return "", errors.New("fixture") }
		}
		receipt, err := RunNativePrune(context.Background(), journal, Policy{Version: 1, Targets: []PolicyTarget{tc.target}}, env)
		if err != nil || len(fake.calls) != 0 || len(receipt.Targets) != 1 ||
			receipt.Targets[0].Outcome != "skipped" || receipt.Targets[0].Reason != tc.reason || receipt.FreedBytes != 0 {
			t.Fatalf("%s: %+v %v calls=%v", tc.name, receipt, err, fake.calls)
		}
	}
	if names, _ := os.ReadDir(journalPath(t, journal)); len(names) != 0 {
		t.Fatalf("skips wrote journal entries: %d", len(names))
	}
}

func TestNativePruneRefusesSymlinkAndForeignRoots(t *testing.T) {
	journal, now := journalFixture(t)
	real := storeFixture(t, "uv_cache")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	fake := &fakePrune{free: map[string]uint64{link: 1}, handles: No}
	receipt, err := RunNativePrune(context.Background(), journal,
		Policy{Version: 1, Targets: []PolicyTarget{{ID: "uv-a", Kind: "uv_cache", Root: link, KeepFreeBytes: 10}}}, fake.env(now))
	if err != nil || len(fake.calls) != 0 || receipt.Targets[0].Reason != "root_refused" {
		t.Fatalf("symlink root admitted: %+v %v", receipt, err)
	}
	if os.Geteuid() != 0 {
		// The filesystem root is owned by root, never by an unprivileged test account.
		if checkNativePruneRoot("uv_cache", "/") != errNativePruneRoot {
			t.Fatal("foreign-owned root admitted")
		}
	}
}

func TestNativePruneFailureKeepsHoldAndStopsLaterRuns(t *testing.T) {
	journal, now := journalFixture(t)
	first, second := storeFixture(t, "uv_cache"), storeFixture(t, "uv_cache")
	fake := &fakePrune{free: map[string]uint64{first: 1, second: 1}, handles: No, runErr: errors.New("fixture-private-output")}
	policy := Policy{Version: 1, Targets: []PolicyTarget{
		{ID: "a-uv", Kind: "uv_cache", Root: first, KeepFreeBytes: 10},
		{ID: "b-uv", Kind: "uv_cache", Root: second, KeepFreeBytes: 10},
	}}
	receipt, err := RunNativePrune(context.Background(), journal, policy, fake.env(now))
	if !errors.Is(err, ErrNativePruneFailed) || len(fake.calls) != 1 || len(receipt.Targets) != 1 ||
		receipt.Targets[0].Outcome != "failed" || receipt.Stopped != ErrNativePruneFailed.Error() {
		t.Fatalf("failure not stopped: %+v %v", receipt, err)
	}
	if _, err := journal.Lstat("pending.json"); err != nil {
		t.Fatal("failed prune released its hold")
	}
	fake.runErr = nil
	receipt, err = RunNativePrune(context.Background(), journal, policy, fake.env(now))
	if !errors.Is(err, ErrJournalHeld) || len(fake.calls) != 1 || receipt.Targets[0].Reason != "journal_refused" {
		t.Fatalf("held journal admitted a new prune: %+v %v", receipt, err)
	}
}

func TestNativePruneCommandIsFixed(t *testing.T) {
	for _, kind := range []string{"go_build_cache", "npm_cache", "gradle_cache", "docker_builder_cache", "scratch", "worktree", "model_cache", "module_store"} {
		if _, _, ok := NativePruneCommand(kind, "/fixture"); ok {
			t.Fatalf("%s has a native prune", kind)
		}
	}
	if _, _, ok := NativePruneCommand("uv_cache", "relative"); ok {
		t.Fatal("relative root accepted")
	}
	if _, _, ok := NativePruneCommand("uv_cache", "/fixture/../x"); ok {
		t.Fatal("unclean root accepted")
	}
}

func journalPath(t *testing.T, root *os.Root) string {
	t.Helper()
	return root.Name()
}
