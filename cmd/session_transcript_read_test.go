package cmd

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

func transcriptReadAdvertised(t *testing.T, run laneop.Exec, shell bool) bool {
	t.Helper()
	handlers, _ := buildNodeJobHandlers(nodeJobHandlerOpts{
		OrgID: "fixture-org", NodeID: "42", WorkspaceDir: t.TempDir(), PermissionsDir: t.TempDir(),
		ShellDisabled: !shell, ShellEnabled: func() bool { return shell },
		ShellPasscodeState: func() (jobs.PasscodeState, error) { return jobs.PasscodeState{}, nil },
		PasscodeThrottle:   jobs.NewPasscodeThrottle(),
		DesktopDisabled:    true, FilesDisabled: true,
		HandlerLog: func(string, ...any) {},
		LaneExec:   run,
	})
	runner := worker.NewRunner(nil, handlers, worker.RunnerConfig{})
	return slices.Contains(runner.SupportedJobTypes(), worker.JobTypeSessionTranscriptRead)
}

func TestSessionTranscriptReadAdvertisedOnlyWithTmuxAndShell(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() != os.Geteuid() {
		if transcriptReadAdvertised(t, func(context.Context, []byte, ...string) ([]byte, error) { return []byte("tmux 3.4\n"), nil }, true) {
			t.Fatal("advertised on an unsupported platform")
		}
		return
	}
	missing := func(context.Context, []byte, ...string) ([]byte, error) { return nil, laneop.ErrTmuxUnavailable }
	if transcriptReadAdvertised(t, missing, true) {
		t.Fatal("advertised without tmux")
	}
	present := func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
		if len(args) == 1 && args[0] == "-V" {
			return []byte("tmux 3.4\n"), nil
		}
		t.Fatalf("advertisement ran a tmux command: %v", args)
		return nil, nil
	}
	if !transcriptReadAdvertised(t, present, true) {
		t.Fatal("not advertised with tmux and the shell gate wired")
	}
	if transcriptReadAdvertised(t, present, false) {
		t.Fatal("advertised with shell disabled")
	}
}

func TestTranscriptResolverFindsOnlyTheObservedPane(t *testing.T) {
	const claudeID = "11111111-2222-4333-8444-555555555555"
	report := laneinventory.Report{Panes: []laneinventory.Pane{
		{Target: "%1", PanePID: 100, ServerPID: 9, Harness: "claude", ThreadID: "11111111-2222-4333-8444-555555555555", HarnessPIDs: []int32{101, 102}},
		{Target: "%2", PanePID: 200, ServerPID: 9, Harness: "codex", ThreadID: "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE", HarnessPIDs: []int32{201}},
		{Target: "%3", PanePID: 300, ServerPID: 9, Harness: "claude", HarnessPIDs: []int32{301}},
		{Target: "%4", PanePID: 400, ServerPID: 9, Harness: "other", ThreadID: claudeID, HarnessPIDs: []int32{401}},
		{Target: "%5", PanePID: 500, ServerPID: 9, Harness: "ace", ThreadID: claudeID, HarnessPIDs: []int32{501}},
		{Target: "%6", PanePID: 600, ServerPID: 9, Harness: "qwen", ThreadID: "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE", HarnessPIDs: []int32{601, 602}},
		{Target: "%7", PanePID: 700, ServerPID: 9, Harness: "qwen", HarnessPIDs: []int32{701}},
	}}
	calls := 0
	resolve := newTranscriptResolver(func(context.Context) (laneinventory.Report, error) { calls++; return report, nil })
	ctx := context.Background()
	if h, id, err := resolve(ctx, "100", "9", "102"); err != nil || h != "claude" || id != claudeID {
		t.Fatalf("claude pane: %s %s %v", h, id, err)
	}
	if h, id, err := resolve(ctx, "200", "9", "201"); err != nil || h != "codex" || id != "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" {
		t.Fatalf("codex pane: %s %s %v", h, id, err)
	}
	if h, id, err := resolve(ctx, "600", "9", "602"); err != nil || h != "qwen" || id != "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" {
		t.Fatalf("qwen pane: %s %s %v", h, id, err)
	}
	for name, args := range map[string][3]string{
		"qwen pane with no session observed": {"700", "9", "701"},
		"qwen pane, another process":         {"600", "9", "603"},
		"no session observed":                {"300", "9", "301"},
		"unsupported harness":                {"400", "9", "401"},
		"harness without store":              {"500", "9", "501"},
		"unknown pane":                       {"999", "9", "101"},
		"other tmux server":                  {"100", "8", "101"},
		"not a number":                       {"abc", "9", "101"},
		"zero":                               {"0", "9", "101"},
		"another harness in pane":            {"100", "9", "777"},
		"harness pid not a number":           {"100", "9", "x"},
		"harness pid zero":                   {"100", "9", "0"},
	} {
		if _, _, err := resolve(ctx, args[0], args[1], args[2]); !errors.Is(err, worker.ErrSessionUnbound) {
			t.Fatalf("%s resolved: %v", name, err)
		}
	}
	failing := newTranscriptResolver(func(context.Context) (laneinventory.Report, error) {
		return laneinventory.Report{}, errors.New("probe failed")
	})
	if _, _, err := failing(ctx, "100", "9", "101"); err == nil || errors.Is(err, worker.ErrSessionUnbound) {
		t.Fatalf("a probe failure must not read as an unbound lane: %v", err)
	}
}

func TestNativeLaneInventoryCarriesTheTranscriptSeam(t *testing.T) {
	if newNativeLaneInventory(t.TempDir(), openNativeTranscript, nil).Deps.Transcript == nil {
		t.Fatal("the lane inventory has no transcript summary")
	}
	if collector := laneinventory.NewNative(t.TempDir()); collector.Deps.Transcript != nil {
		t.Fatal("the bare native collector reads transcripts")
	}
}

func TestTranscriptResolverServesTheExactBoundProcess(t *testing.T) {
	const outer = "11111111-2222-4333-8444-555555555555"
	const inner = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const other = "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	ctx := context.Background()
	resolveFor := func(p laneinventory.Pane, harnessPID string) (string, error) {
		p.PanePID, p.ServerPID, p.Harness = 100, 9, "claude"
		resolve := newTranscriptResolver(func(context.Context) (laneinventory.Report, error) {
			return laneinventory.Report{Panes: []laneinventory.Pane{p}}, nil
		})
		_, id, err := resolve(ctx, "100", "9", harnessPID)
		return id, err
	}
	// A harness started inside another's terminal gets its own session, and the
	// outer one still gets its own.
	nested := laneinventory.Pane{ThreadID: outer, HarnessPIDs: []int32{101, 103}, PIDThreads: map[int32]string{101: outer, 103: inner}}
	if id, err := resolveFor(nested, "103"); err != nil || id != inner {
		t.Fatalf("nested process: %s %v", id, err)
	}
	if id, err := resolveFor(nested, "101"); err != nil || id != outer {
		t.Fatalf("outer process: %s %v", id, err)
	}
	// A launcher child that names no session of its own gets the pane's session
	// while only one session was observed there.
	launcher := laneinventory.Pane{ThreadID: outer, HarnessPIDs: []int32{101, 103}, PIDThreads: map[int32]string{101: outer}}
	if id, err := resolveFor(launcher, "103"); err != nil || id != outer {
		t.Fatalf("launcher child: %s %v", id, err)
	}
	// Two different sessions in the pane and a process naming neither: refuse.
	ambiguous := laneinventory.Pane{ThreadID: outer, HarnessPIDs: []int32{101, 103, 104}, PIDThreads: map[int32]string{101: outer, 104: other}}
	if _, err := resolveFor(ambiguous, "103"); !errors.Is(err, worker.ErrSessionUnbound) {
		t.Fatalf("ambiguous process was served: %v", err)
	}
	// A process outside the observed harness tree (a sibling, or a harness of
	// another kind nested inside it) is never served.
	for _, pid := range []string{"102", "105"} {
		if _, err := resolveFor(nested, pid); !errors.Is(err, worker.ErrSessionUnbound) {
			t.Fatalf("process %s outside the tree was served: %v", pid, err)
		}
	}
}
