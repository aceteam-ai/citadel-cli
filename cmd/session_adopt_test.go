package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	"github.com/aceteam-ai/citadel-cli/internal/sessionadopt"
)

func runSessionAdopt(t *testing.T, deps sessionAdoptDeps, args ...string) (sessionadopt.Plan, error) {
	t.Helper()
	dir := t.TempDir()
	command := newSessionAdoptCommand(&dir, deps)
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&out)
	command.SetArgs(args)
	command.SetContext(context.Background())
	if err := command.Execute(); err != nil {
		return sessionadopt.Plan{}, err
	}
	var plan sessionadopt.Plan
	if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
		t.Fatalf("output %q: %v", out.String(), err)
	}
	return plan, nil
}

// The plan only reads: the one tmux command it may run is capture-pane on
// the validated pane id, and it never writes a declaration.
func TestSessionAdoptPlanIsReadOnly(t *testing.T) {
	rule := strings.Repeat("─", 20)
	var calls [][]string
	deps := sessionAdoptDeps{
		collect: func(context.Context, string) (laneinventory.Report, error) {
			return laneinventory.Report{Panes: []laneinventory.Pane{{
				Session: "work", Window: "@1", Target: "%3", Command: "claude", Cwd: "/srv/fixture",
				Harness: "claude", ThreadID: "0f8e1c2a-3b4d-4e5f-8a9b-0c1d2e3f4a5b",
			}}}, nil
		},
		declarations: func(string) (declaredsession.Snapshot, error) { return declaredsession.Snapshot{}, nil },
		exec: func() laneop.Exec {
			return func(_ context.Context, _ []byte, args ...string) ([]byte, error) {
				calls = append(calls, args)
				return []byte("answer\n" + rule + "\n> \n" + rule + "\n"), nil
			}
		},
	}
	plan, err := runSessionAdopt(t, deps, "--pane", "%3", "--name", "bizdev")
	if err != nil {
		t.Fatal(err)
	}
	if !plan.DryRun || plan.CutoverAvailable || len(plan.Candidates) != 1 || !plan.Candidates[0].Ready || plan.Candidates[0].Name != "bizdev" {
		t.Fatalf("plan %+v", plan)
	}
	if len(calls) != 1 || !slices.Equal(calls[0], []string{"capture-pane", "-p", "-J", "-t", "%3"}) {
		t.Fatalf("tmux calls %q", calls)
	}
}

func TestSessionAdoptRefusesBadFlags(t *testing.T) {
	deps := sessionAdoptDeps{
		collect: func(context.Context, string) (laneinventory.Report, error) {
			t.Fatal("collector reached before flag validation")
			return laneinventory.Report{}, nil
		},
	}
	for _, args := range [][]string{{"--pane", "work:1"}, {"--name", "bizdev"}} {
		if _, err := runSessionAdopt(t, deps, args...); err == nil {
			t.Fatalf("%q accepted", args)
		}
	}
}
