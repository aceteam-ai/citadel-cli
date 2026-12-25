//go:build linux

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/agentsprobe"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/spf13/cobra"
)

type aceFixture struct {
	dir      string
	probes   int
	opened   int
	closed   int
	rootRuns int
	fake     *declaredFakeLifecycle
}

func newAceFixture(t *testing.T, states map[string]agentsprobe.AuthState) (*aceFixture, *cobra.Command) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("declared session storage requires an unprivileged owner")
	}
	f := &aceFixture{dir: declaredCommandTempDir(t), fake: &declaredFakeLifecycle{}}
	deps := aceDeps{
		probe: func(context.Context) []agentsprobe.VendorAgent {
			f.probes++
			return aceAgents(states)
		},
		openStore: declaredsession.OpenStore,
		openManager: func(selected string) (declaredLifecycle, func() error, error) {
			f.opened++
			if selected != f.dir {
				t.Fatalf("selected unexpected directory: %q", selected)
			}
			return f.fake, func() error { f.closed++; return nil }, nil
		},
		homeDir: func() (string, error) { return "/home/fixture", nil },
	}
	root := &cobra.Command{Use: "fixture", PersistentPreRun: func(*cobra.Command, []string) { f.rootRuns++ }}
	root.AddCommand(newAceCommand(deps))
	return f, root
}

func runAceFixture(root *cobra.Command, args ...string) (string, string, error) {
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(append([]string{"ace"}, args...))
	err := root.Execute()
	return stdout.String(), stderr.String(), err
}

func TestAceDeclaresAndStartsOnTheSignedInHarness(t *testing.T) {
	for _, tc := range []struct {
		states  map[string]agentsprobe.AuthState
		harness string
		command string
	}{
		{map[string]agentsprobe.AuthState{"claude": agentsprobe.AuthStateAuthed}, "claude-code", "claude"},
		{map[string]agentsprobe.AuthState{"codex": agentsprobe.AuthStateAuthed}, "codex", "codex"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			f, root := newAceFixture(t, tc.states)
			stdout, stderr, err := runAceFixture(root, "--node-config-dir", f.dir)
			if err != nil {
				t.Fatal(err)
			}
			if f.rootRuns != 0 || f.probes != 1 || f.opened != 1 || f.closed != 1 || f.fake.action != "start" || f.fake.name != "ace" {
				t.Fatalf("fixture = %+v", f)
			}
			if !json.Valid([]byte(stdout)) || !strings.Contains(stderr, "using "+tc.command) {
				t.Fatalf("stdout=%q stderr=%q", stdout, stderr)
			}
			snapshot, err := declaredsession.LoadConfig(f.dir)
			if err != nil {
				t.Fatal(err)
			}
			d, ok := snapshot.Lookup("ace")
			if !ok || d.Harness != tc.harness || d.Command[0] != tc.command || d.Cwd != "/home/fixture" || d.Env["ACETEAM_SESSION_NAME"] != "ace" || !d.AceTeam.Register {
				t.Fatalf("declaration = %+v", d)
			}
		})
	}
}

func TestAceExplicitHarnessOverridesDefault(t *testing.T) {
	f, root := newAceFixture(t, map[string]agentsprobe.AuthState{"claude": agentsprobe.AuthStateAuthed, "codex": agentsprobe.AuthStateAuthed})
	if _, stderr, err := runAceFixture(root, "--node-config-dir", f.dir, "--harness", "codex", "--cwd", "/srv/ace"); err != nil || !strings.Contains(stderr, "using codex") {
		t.Fatalf("err=%v stderr=%q", err, stderr)
	}
	snapshot, _ := declaredsession.LoadConfig(f.dir)
	if d, _ := snapshot.Lookup("ace"); d.Harness != "codex" || d.Cwd != "/srv/ace" {
		t.Fatalf("declaration = %+v", d)
	}
}

func TestAceRefusesRelativeCwd(t *testing.T) {
	f, root := newAceFixture(t, map[string]agentsprobe.AuthState{"codex": agentsprobe.AuthStateAuthed})
	_, _, err := runAceFixture(root, "--node-config-dir", f.dir, "--cwd", "relative/path")
	if err == nil || !strings.Contains(err.Error(), "--cwd must be an absolute path") {
		t.Fatalf("relative cwd: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(f.dir, "sessions.yaml")); !os.IsNotExist(statErr) {
		t.Fatal("relative cwd wrote sessions.yaml")
	}
}

func TestAceRecoveryIncompleteHasStopThenStartHint(t *testing.T) {
	f, root := newAceFixture(t, map[string]agentsprobe.AuthState{"codex": agentsprobe.AuthStateAuthed})
	f.fake.classification = "recovery_incomplete"
	f.fake.err = declaredsession.ErrManager
	stdout, _, err := runAceFixture(root, "--node-config-dir", f.dir)
	if err == nil || !strings.Contains(err.Error(), "citadel sessions stop, then citadel sessions start") ||
		!strings.Contains(stdout, `"classification":"recovery_incomplete"`) {
		t.Fatalf("recovery guidance: stdout=%q err=%v", stdout, err)
	}
}

func TestAceRefusesWithoutASignedInHarness(t *testing.T) {
	f, root := newAceFixture(t, map[string]agentsprobe.AuthState{"claude": agentsprobe.AuthStateNo})
	_, _, err := runAceFixture(root, "--node-config-dir", f.dir)
	if err == nil || !strings.Contains(err.Error(), "no signed-in supported harness") {
		t.Fatalf("err = %v", err)
	}
	if f.opened != 0 {
		t.Fatal("started without a harness")
	}
	if _, statErr := os.Stat(filepath.Join(f.dir, "sessions.yaml")); !os.IsNotExist(statErr) {
		t.Fatal("refusal wrote sessions.yaml")
	}
}

func TestAceStartsAnExistingDeclarationUnchanged(t *testing.T) {
	f, root := newAceFixture(t, map[string]agentsprobe.AuthState{"claude": agentsprobe.AuthStateAuthed})
	raw := "sessions:\n  - name: ace\n    harness: codex\n    command: [codex]\n    cwd: /srv/ace\n"
	path := filepath.Join(f.dir, "sessions.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runAceFixture(root, "--node-config-dir", f.dir); err != nil || !strings.Contains(stderr, "existing declaration on codex") {
		t.Fatalf("err=%v stderr=%q", err, stderr)
	}
	if f.probes != 0 || f.fake.action != "start" {
		t.Fatalf("fixture = %+v", f)
	}
	if now, _ := os.ReadFile(path); string(now) != raw {
		t.Fatal("existing declaration rewritten")
	}
	// Asking for a different harness than the one declared is refused.
	_, root2 := newAceFixture(t, nil)
	if _, _, err := runAceFixture(root2, "--node-config-dir", f.dir, "--harness", "claude"); err == nil || !strings.Contains(err.Error(), "already declared") {
		t.Fatalf("err = %v", err)
	}
	_, root3 := newAceFixture(t, nil)
	if _, _, err := runAceFixture(root3, "--node-config-dir", f.dir, "--cwd", "/srv/other"); err == nil || !strings.Contains(err.Error(), "--cwd applies only to a new declaration") {
		t.Fatalf("existing declaration accepted --cwd: %v", err)
	}
}

func TestAceRefusesNodeDirOverrideAndBadHarness(t *testing.T) {
	f, root := newAceFixture(t, map[string]agentsprobe.AuthState{"claude": agentsprobe.AuthStateAuthed})
	t.Setenv("CITADEL_NODE_DIR", f.dir)
	if _, _, err := runAceFixture(root, "--node-config-dir", f.dir); err == nil || !strings.Contains(err.Error(), "node-dir") {
		t.Fatalf("err = %v", err)
	}
	t.Setenv("CITADEL_NODE_DIR", "")
	_, root2 := newAceFixture(t, nil)
	if _, _, err := runAceFixture(root2, "--node-config-dir", f.dir, "--harness", "gemini"); err == nil || !strings.Contains(err.Error(), "unsupported harness") {
		t.Fatalf("err = %v", err)
	}
	if f.opened != 0 || f.probes != 0 {
		t.Fatalf("fixture = %+v", f)
	}
}
