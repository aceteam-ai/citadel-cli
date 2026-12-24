package sessionadopt

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
)

// Synthetic fixtures only: the screens follow the recognizer's own fixtures.
var rule = strings.Repeat("─", 20)

const (
	threadA = "0f8e1c2a-3b4d-4e5f-8a9b-0c1d2e3f4a5b"
	threadB = "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
)

func idleScreen() string { return "answer\n" + rule + "\n> \n" + rule + "\n  ? for shortcuts\n" }
func busyScreen() string {
	return "✻ Working… (esc to interrupt)\n" + rule + "\n> \n" + rule + "\n"
}
func draftScreen() string { return rule + "\n> half typed\n" + rule + "\n" }
func dialogScreen() string {
	return " Do you want to proceed?\n ❯ 1. Yes\n   2. No\n"
}

func claudePane(target, thread string) laneinventory.Pane {
	return laneinventory.Pane{Session: "work", Window: "@1", Target: target, Command: "claude", Cwd: "/srv/fixture", Harness: "claude", ThreadID: thread}
}

func screens(m map[string]string) func(context.Context, string) (string, error) {
	return func(_ context.Context, target string) (string, error) {
		text, ok := m[target]
		if !ok {
			return "", errors.New("no such pane")
		}
		return text, nil
	}
}

func declarations(t *testing.T, names ...string) declaredsession.Snapshot {
	t.Helper()
	raw := "sessions:\n"
	for _, name := range names {
		raw += "  - name: " + name + "\n    harness: claude-code\n    command: [claude]\n    cwd: /tmp\n"
	}
	if len(names) == 0 {
		return declaredsession.Snapshot{}
	}
	snapshot, err := declaredsession.DecodeConfig([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func one(t *testing.T, plan Plan) Candidate {
	t.Helper()
	if !plan.DryRun || plan.CutoverAvailable || len(plan.Candidates) != 1 {
		t.Fatalf("plan %+v", plan)
	}
	return plan.Candidates[0]
}

func TestSelectedIdlePaneIsReadyWithResumeReference(t *testing.T) {
	upper := strings.ToUpper(threadA)
	c := one(t, Build(context.Background(), Inputs{
		Report:       laneinventory.Report{Panes: []laneinventory.Pane{claudePane("%3", upper), claudePane("%4", threadB)}},
		Declarations: declarations(t, "other"),
		Capture:      screens(map[string]string{"%3": idleScreen()}),
		Target:       "%3", Name: "bizdev",
	}))
	if !c.Ready || len(c.Refusals) != 0 || c.ResumeReference != threadA || c.Name != "bizdev" || c.Cwd != "/srv/fixture" || !slices.Equal(c.Steps, Steps) {
		t.Fatalf("candidate %+v", c)
	}
}

func TestScreenRefusals(t *testing.T) {
	cases := map[string]string{
		RefusalHarnessBusy:        busyScreen(),
		RefusalPromptOpen:         dialogScreen(),
		RefusalDraftPending:       draftScreen(),
		RefusalScreenUnrecognized: "user@host:~$ ",
	}
	for want, screen := range cases {
		c := one(t, Build(context.Background(), Inputs{
			Report:  laneinventory.Report{Panes: []laneinventory.Pane{claudePane("%3", threadA)}},
			Capture: screens(map[string]string{"%3": screen}),
			Target:  "%3", Name: "bizdev",
		}))
		if c.Ready || !slices.Equal(c.Refusals, []string{want}) || c.Steps != nil {
			t.Fatalf("%s: candidate %+v", want, c)
		}
	}
	c := one(t, Build(context.Background(), Inputs{
		Report: laneinventory.Report{Panes: []laneinventory.Pane{claudePane("%3", threadA)}},
		Target: "%3", Name: "bizdev",
	}))
	if c.Ready || !slices.Equal(c.Refusals, []string{RefusalScreenUnavailable}) {
		t.Fatalf("nil capture: %+v", c)
	}
}

func TestRefusedPaneIsNeverCaptured(t *testing.T) {
	captured := 0
	capture := func(context.Context, string) (string, error) { captured++; return idleScreen(), nil }
	panes := []laneinventory.Pane{
		claudePane("%1", ""),
		{Target: "%2", Harness: "qwen", ThreadID: threadA},
		func() laneinventory.Pane { p := claudePane("%5", threadA); p.DeclaredSession = "held"; return p }(),
		func() laneinventory.Pane {
			p := claudePane("%6", threadA)
			p.PIDThreads = map[int32]string{7: threadB}
			return p
		}(),
		{Target: "%7", Harness: "other"},
	}
	plan := Build(context.Background(), Inputs{Report: laneinventory.Report{Panes: panes}, Capture: capture})
	if captured != 0 {
		t.Fatalf("captured %d refused panes", captured)
	}
	want := map[string][]string{
		"%1": {RefusalNoResumeReference, RefusalNameRequired},
		"%2": {RefusalHarnessUnsupported, RefusalNameRequired},
		"%5": {RefusalAlreadyDeclared, RefusalNameRequired},
		"%6": {RefusalResumeAmbiguous, RefusalNameRequired},
	}
	if len(plan.Candidates) != len(want) {
		t.Fatalf("candidates %+v", plan.Candidates)
	}
	for _, c := range plan.Candidates {
		if c.Ready || !slices.Equal(c.Refusals, want[c.Target]) {
			t.Fatalf("%s: %+v", c.Target, c)
		}
	}
}

func TestNameChecks(t *testing.T) {
	base := Inputs{
		Report:  laneinventory.Report{Panes: []laneinventory.Pane{claudePane("%3", threadA)}},
		Capture: screens(map[string]string{"%3": idleScreen()}),
		Target:  "%3",
	}
	cases := []struct {
		name string
		decl []string
		err  error
		want string
	}{
		{"Bizdev", nil, nil, RefusalNameInvalid},
		{"bizdev", []string{"bizdev"}, nil, RefusalNameDeclared},
		{"bizdev", nil, errors.New("unreadable"), RefusalDeclarationsUnknown},
	}
	for _, tc := range cases {
		in := base
		in.Name, in.Declarations, in.DeclarationsErr = tc.name, declarations(t, tc.decl...), tc.err
		c := one(t, Build(context.Background(), in))
		if c.Ready || !slices.Equal(c.Refusals, []string{tc.want}) {
			t.Fatalf("%s: %+v", tc.want, c)
		}
	}
}

func TestUnknownTargetIsReported(t *testing.T) {
	c := one(t, Build(context.Background(), Inputs{
		Report: laneinventory.Report{Panes: []laneinventory.Pane{claudePane("%3", threadA)}},
		Target: "%9", Name: "bizdev",
	}))
	if c.Target != "%9" || c.Ready || !slices.Equal(c.Refusals, []string{RefusalPaneNotFound}) {
		t.Fatalf("candidate %+v", c)
	}
}

func TestValidTarget(t *testing.T) {
	for _, ok := range []string{"%0", "%123"} {
		if !ValidTarget(ok) {
			t.Fatal(ok)
		}
	}
	for _, bad := range []string{"", "%", "3", "work:1.0", "%1;kill-server", "%-1"} {
		if ValidTarget(bad) {
			t.Fatal(bad)
		}
	}
}
