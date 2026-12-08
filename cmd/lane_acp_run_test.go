package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/acpsession"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

type acpRunCapture struct {
	cfg acpsession.Config
	ran bool
}

func testACPRunDeps(t *testing.T, cap *acpRunCapture, runErr error) laneACPRunDeps {
	t.Helper()
	home := t.TempDir()
	return laneACPRunDeps{
		registry:  harnessregistry.Default,
		supported: func() bool { return true },
		identity: func(h string) (acpsession.Identity, error) {
			if h != "" {
				return acpsession.Identity{User: "u", Home: h, Path: "/usr/bin"}, nil
			}
			return acpsession.Identity{User: "u", Home: home, Path: "/usr/bin"}, nil
		},
		resolve: func(name, _ string) (string, bool) {
			if name == "agy" {
				return "/opt/fake/agy", true
			}
			return "", false
		},
		getwd:    func() (string, error) { return "/work/dir", nil },
		checkDir: func(string) error { return nil },
		run: func(ctx context.Context, cfg acpsession.Config) error {
			cap.cfg, cap.ran = cfg, true
			p, err := cfg.Work.Next(ctx)
			if err != nil {
				return err
			}
			cfg.Sink.State(acpsession.LaneState{Kind: acpsession.StateBusy})
			cfg.Sink.Event(acpsession.Event{Kind: acpsession.EventMessage, Turn: 1, Text: "echo:" + p.Text})
			outcome := acpsession.TurnCompleted
			if runErr != nil {
				return runErr
			}
			cfg.Work.Done(p, acpsession.TurnResult{Outcome: outcome})
			cfg.Sink.State(acpsession.LaneState{Kind: acpsession.StateIdle})
			return nil
		},
	}
}

func execACP(t *testing.T, d laneACPRunDeps, stdin string, args ...string) (string, error) {
	t.Helper()
	c := newLaneACPRunCommand(d)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(io.Discard)
	c.SetIn(strings.NewReader(stdin))
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func promptFile(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "p.txt")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLaneACPRunIsExperimentalAndRegistered(t *testing.T) {
	c := newLaneACPRunCommand(liveLaneACPRunDeps())
	if c.Hidden || !strings.Contains(c.Short, "Experimental") {
		t.Fatalf("the command must be visible and say it is experimental: hidden=%v short=%q", c.Hidden, c.Short)
	}
	found := false
	for _, sub := range newLaneBindCommand().Commands() {
		found = found || sub.Name() == "acp-run"
	}
	if !found {
		t.Fatal("acp-run is not under `lane`")
	}
}

func TestLaneACPRunServesASeatHarnessAndPrintsJSONLines(t *testing.T) {
	wantDir, _ := filepath.Abs("/work/dir")
	var cap acpRunCapture
	out, err := execACP(t, testACPRunDeps(t, &cap, nil), "", "--harness", "agy", "--prompt-file", promptFile(t, "do the thing"))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"state","state":"busy"}
{"type":"event","kind":"message","turn":1,"text":"echo:do the thing"}
{"type":"state","state":"idle"}
`
	if out != want {
		t.Fatalf("stdout:\n%s\nwant:\n%s", out, want)
	}
	if cap.cfg.Entry.ID != "antigravity" || cap.cfg.Binary != "/opt/fake/agy" || cap.cfg.Dir != wantDir {
		t.Fatalf("config = %+v", cap.cfg)
	}
	if _, deny := cap.cfg.Policy.(acpsession.DenyAll); !deny {
		t.Fatalf("default policy = %T, want DenyAll", cap.cfg.Policy)
	}
}

func TestLaneACPRunReadsThePromptFromStdin(t *testing.T) {
	var cap acpRunCapture
	out, err := execACP(t, testACPRunDeps(t, &cap, nil), "from stdin", "--harness", "antigravity", "--prompt-file", "-")
	if err != nil || !strings.Contains(out, "echo:from stdin") {
		t.Fatalf("out %q err %v", out, err)
	}
}

func TestLaneACPRunRefusals(t *testing.T) {
	p := promptFile(t, "x")
	cases := map[string]struct {
		args []string
		edit func(*laneACPRunDeps)
		want string
	}{
		"gateway harness": {args: []string{"--harness", "claude", "--prompt-file", p}, want: "seat-authenticated"},
		"unknown":         {args: []string{"--harness", "nope", "--prompt-file", p}, want: "not in the registry"},
		"unsupported OS": {args: []string{"--harness", "agy", "--prompt-file", p},
			edit: func(d *laneACPRunDeps) { d.supported = func() bool { return false } }, want: "Linux"},
		"bad tool kind":  {args: []string{"--harness", "agy", "--prompt-file", p, "--allow-tool-kind", "rm_rf"}, want: "not an ACP tool kind"},
		"missing prompt": {args: []string{"--harness", "agy", "--prompt-file", filepath.Join(t.TempDir(), "none")}, want: "unreadable"},
		"binary not found": {args: []string{"--harness", "agy", "--prompt-file", p},
			edit: func(d *laneACPRunDeps) { d.resolve = func(string, string) (string, bool) { return "", false } }, want: "not found or is not trustworthy"},
		"oversized prompt": {args: []string{"--harness", "agy", "--prompt-file", promptFile(t, strings.Repeat("a", acpsession.MaxPromptBytes+1))}, want: "too large"},
		"no harness":       {args: []string{"--prompt-file", p}, want: "harness"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var cap acpRunCapture
			d := testACPRunDeps(t, &cap, nil)
			if c.edit != nil {
				c.edit(&d)
			}
			_, err := execACP(t, d, "", c.args...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if cap.ran {
				t.Fatal("the supervisor ran despite the refusal")
			}
		})
	}
}

func TestLaneACPRunAllowToolKindBuildsAKindPolicy(t *testing.T) {
	var cap acpRunCapture
	_, err := execACP(t, testACPRunDeps(t, &cap, nil), "", "--harness", "agy", "--prompt-file", promptFile(t, "x"),
		"--allow-tool-kind", "read", "--allow-tool-kind", "search")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cap.cfg.Policy.(acpsession.KindPolicy); !ok {
		t.Fatalf("policy = %T", cap.cfg.Policy)
	}
}

func TestLaneACPRunFailsWhenThePromptDidNotComplete(t *testing.T) {
	d := testACPRunDeps(t, &acpRunCapture{}, nil)
	d.run = func(ctx context.Context, cfg acpsession.Config) error {
		p, _ := cfg.Work.Next(ctx)
		cfg.Work.Done(p, acpsession.TurnResult{Outcome: acpsession.TurnChildCrashed})
		return nil
	}
	_, err := execACP(t, d, "", "--harness", "agy", "--prompt-file", promptFile(t, "x"))
	if err == nil || !strings.Contains(err.Error(), "child_crashed") {
		t.Fatalf("err = %v", err)
	}
	d.run = func(context.Context, acpsession.Config) error { return errors.New("boom") }
	if _, err := execACP(t, d, "", "--harness", "agy", "--prompt-file", promptFile(t, "x")); err == nil {
		t.Fatal("a supervisor error was swallowed")
	}
}

// The startup hooks that print to stdout or check for updates skip this command:
// stdout is its event stream.
func TestLaneACPRunIsExemptFromStartupOutput(t *testing.T) {
	c, _, err := rootCmd.Find([]string{"lane", "acp-run"})
	if err != nil || c == nil || c.Name() != "acp-run" {
		t.Fatalf("find: %v %v", c, err)
	}
	if !isLaneACPRunCommand(c) {
		t.Fatalf("path %q is not exempt", c.CommandPath())
	}
	if isLaneACPRunCommand(nil) {
		t.Fatal("nil command matched")
	}
}

func TestLaneACPRunChecksTheWorkingDirectory(t *testing.T) {
	open := t.TempDir()
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	var cap acpRunCapture
	d := testACPRunDeps(t, &cap, nil)
	d.checkDir = liveLaneACPRunDeps().checkDir
	_, err := execACP(t, d, "", "--harness", "agy", "--prompt-file", promptFile(t, "x"), "--cwd", open)
	if err == nil || !strings.Contains(err.Error(), "working directory") || cap.ran {
		t.Fatalf("err = %v ran = %v", err, cap.ran)
	}
	if runtime.GOOS != "windows" {
		if _, err := execACP(t, d, "", "--harness", "agy", "--prompt-file", promptFile(t, "x"), "--cwd", filepath.Join(t.TempDir(), "missing")); err == nil {
			t.Fatal("a missing working directory was accepted")
		}
	}
}

func TestLaneACPRunHelpSaysThePolicyIsAdvisory(t *testing.T) {
	if !strings.Contains(newLaneACPRunCommand(liveLaneACPRunDeps()).Long, "advisory") {
		t.Fatal("the help does not say the permission policy is advisory")
	}
}
