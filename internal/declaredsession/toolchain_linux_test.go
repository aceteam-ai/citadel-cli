//go:build linux

package declaredsession

import (
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/procscope"
	"github.com/aceteam-ai/citadel-cli/internal/toolchain"
)

func writeToolchainDeclarationFixture(t *testing.T, store *Store) {
	t.Helper()
	raw := strings.Replace(fixtureConfig, "automated-citadel", "fixture", 1) +
		"    toolchain:\n      tools:\n        - tool: fixturetool\n          constraint: '>=1.4'\n"
	if err := os.WriteFile(filepath.Join(store.NodeDir(), "sessions.yaml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestLaunchRefusesUnsatisfiedToolchainBeforeAnyReservation is the regression:
// a declared session whose manifest the runtime does not satisfy must refuse at
// preflight, with the diff, and must not touch a reservation, marker or process.
func TestLaunchRefusesUnsatisfiedToolchainBeforeAnyReservation(t *testing.T) {
	store, session := fixtureStore(t)
	writeToolchainDeclarationFixture(t, store)
	launches := 0
	checks := 0
	m := &Manager{store: store, executable: "/fixture/citadel", version: "fixture-version", ops: managerOps{
		inspect: func(context.Context, string) (procscope.Observation, error) {
			return procscope.Observation{}, nil
		},
		socket: func(*SessionStore) (managerSocket, error) { return managerSocket{}, nil },
		launch: func(context.Context, string, string, string, string, string, bool) (int, error) {
			launches++
			return 0, ErrManager
		},
	}, checkToolchain: func(ctx context.Context, declaration Declaration) (toolchain.Report, error) {
		checks++
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("preflight context is unbounded")
		}
		if declaration.Toolchain == nil || declaration.Toolchain.Tools[0].Name != "fixturetool" {
			t.Fatal("preflight did not receive the declaration's manifest")
		}
		report := toolchain.Report{Runtime: "host", Findings: []toolchain.Finding{{Tool: "fixturetool", Constraint: ">=1.4", Status: toolchain.StatusMissing}}}
		return report, ErrToolchainUnsatisfied
	}}
	status, err := m.Start(context.Background(), "fixture")
	if !errors.Is(err, ErrToolchainUnsatisfied) || status.Classification != toolchain.ReasonToolchainUnsatisfied {
		t.Fatalf("unsatisfied toolchain did not refuse at preflight: %+v %v", status, err)
	}
	if !strings.Contains(err.Error(), "fixturetool: missing") {
		t.Fatalf("refusal did not carry the diff: %v", err)
	}
	if checks != 1 || launches != 0 {
		t.Fatalf("preflight ran %d times and launched %d times", checks, launches)
	}
	if _, present, err := session.ReadState(); err == nil && present {
		t.Fatal("a refused launch left a durable reservation")
	}
	if _, present, err := session.ReadStopMarker(); err == nil && present {
		t.Fatal("a refused launch left a stop marker")
	}
}

// TestLaunchProceedsWhenToolchainIsSatisfied keeps the preflight from becoming a
// blanket refusal.
func TestLaunchProceedsWhenToolchainIsSatisfied(t *testing.T) {
	store, _ := fixtureStore(t)
	writeToolchainDeclarationFixture(t, store)
	launches := 0
	m := &Manager{store: store, executable: "/fixture/citadel", version: "fixture-version", ops: managerOps{
		inspect: func(context.Context, string) (procscope.Observation, error) {
			return procscope.Observation{}, nil
		},
		socket: func(*SessionStore) (managerSocket, error) { return managerSocket{}, nil },
		launch: func(context.Context, string, string, string, string, string, bool) (int, error) {
			launches++
			return 0, ErrManager
		},
	}, checkToolchain: func(context.Context, Declaration) (toolchain.Report, error) {
		return toolchain.Report{Runtime: "host", Satisfied: true}, nil
	}}
	status, err := m.Start(context.Background(), "fixture")
	if !errors.Is(err, ErrManager) || status.Classification != "isolation_unavailable" {
		t.Fatalf("satisfied toolchain did not reach the launcher: %+v %v", status, err)
	}
	if launches != 1 {
		t.Fatalf("satisfied toolchain launched %d times", launches)
	}
}

// TestUnobservedToolchainRuntimeIsARefusal keeps a failed observation from
// reading as a pass.
func TestUnobservedToolchainRuntimeIsARefusal(t *testing.T) {
	store, _ := fixtureStore(t)
	writeToolchainDeclarationFixture(t, store)
	launches := 0
	m := &Manager{store: store, executable: "/fixture/citadel", version: "fixture-version", ops: managerOps{
		inspect: func(context.Context, string) (procscope.Observation, error) {
			return procscope.Observation{}, nil
		},
		socket: func(*SessionStore) (managerSocket, error) { return managerSocket{}, nil },
		launch: func(context.Context, string, string, string, string, string, bool) (int, error) {
			launches++
			return 0, ErrManager
		},
	}, checkToolchain: func(context.Context, Declaration) (toolchain.Report, error) {
		return toolchain.Report{}, ErrToolchainUnobserved
	}}
	status, err := m.Start(context.Background(), "fixture")
	if !errors.Is(err, ErrToolchainUnobserved) || status.Classification != "toolchain_unobserved" || launches != 0 {
		t.Fatalf("unobserved runtime was not refused: %+v %v launches=%d", status, err, launches)
	}
}

// TestHostToolchainResolverUsesTheDeclaredPathPrepend pins which PATH the host
// check observes.
func TestHostToolchainResolverUsesTheDeclaredPathPrepend(t *testing.T) {
	dir := t.TempDir()
	declaration := Declaration{Name: "fixture", Harness: "other", Mode: "interactive", Command: []string{"harness"}, Cwd: "/tmp",
		PathPrepend: []string{dir},
		Toolchain:   &toolchain.Manifest{Tools: []toolchain.Tool{{Name: "fixturetool", Constraint: ">=1.4"}}}}
	resolver, err := ToolchainResolver(declaration)
	if err != nil {
		t.Fatalf("host resolver refused: %v", err)
	}
	report, err := toolchain.Check(context.Background(), declaration.Toolchain, resolver)
	if err != nil && !errors.Is(err, ErrToolchainUnsatisfied) {
		t.Fatalf("check failed: %v", err)
	}
	if report.Runtime != "host" || report.Satisfied {
		t.Fatalf("empty PATH fixture reported satisfied: %+v", report)
	}
	if _, err := ToolchainResolver(Declaration{Name: "fixture"}); err == nil {
		t.Fatal("resolver accepted a declaration with no manifest")
	}
}

func TestSessionPathExpandsOwnerHomeAndUsesHolderBase(t *testing.T) {
	owner, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/worker-only:/usr/bin")
	path, err := sessionPath(Declaration{PathPrepend: []string{"~/bin"}})
	if err != nil || len(path) != 4 || path[0] != filepath.Join(owner.HomeDir, "bin") || strings.Join(path[1:], ":") != holderBasePATH {
		t.Fatalf("session path did not expand owner home: %q %v", path, err)
	}
	if _, err := sessionPath(Declaration{PathPrepend: []string{"relative"}}); !errors.Is(err, ErrConfig) {
		t.Fatalf("relative prepended path accepted: %v", err)
	}
}
