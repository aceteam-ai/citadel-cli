package toolchain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type recordingRunner struct {
	calls [][]string
	err   error
}

func (r *recordingRunner) Run(_ context.Context, name string, args ...string) error {
	r.calls = append(r.calls, append([]string{name}, args...))
	return r.err
}

func pinnedFlake() Flake {
	return Flake{Repo: "example-org/example-repo", Commit: strings.Repeat("a", 40), Attr: "default"}
}

func TestEnsureRunsOnlyThePinnedFlakeReference(t *testing.T) {
	for _, mode := range []Mode{ModeBuild, ModeInstall} {
		runner := &recordingRunner{}
		result, err := Ensure(context.Background(), EnsureRequest{Mode: mode, Flake: pinnedFlake(), ProfileDir: filepath.Join(t.TempDir(), "profiles", "fixture")}, runner, func(string) (string, error) {
			return "/fixture/bin/nix", nil
		})
		if err != nil {
			t.Fatalf("ensure refused: %v", err)
		}
		if len(runner.calls) != 1 || len(result.Steps) != 1 {
			t.Fatalf("ensure did not run exactly one step: %+v %+v", runner.calls, result)
		}
		call := runner.calls[0]
		if call[0] != "/fixture/bin/nix" {
			t.Fatalf("ensure did not run the resolved nix binary: %+v", call)
		}
		wantRef := "github:example-org/example-repo/" + strings.Repeat("a", 40) + "#default"
		if mode == ModeBuild {
			if call[1] != "build" || !strings.Contains(strings.Join(call, " "), wantRef) {
				t.Fatalf("build step wrong: %+v", call)
			}
		} else if call[1] != "profile" || call[2] != "install" || !strings.Contains(strings.Join(call, " "), wantRef) {
			t.Fatalf("install step wrong: %+v", call)
		}
	}
}

func TestEnsureRefusesUnpinnedFlakeAndMissingNix(t *testing.T) {
	runner := &recordingRunner{}
	lookup := func(string) (string, error) { return "/fixture/bin/nix", nil }

	if _, err := Ensure(context.Background(), EnsureRequest{Mode: ModeBuild, Flake: Flake{Repo: "example-org/example-repo", Commit: "main"}}, runner, lookup); !errors.Is(err, ErrUnpinnedFlake) {
		t.Fatalf("branch-pinned flake accepted: %v", err)
	}
	if _, err := Ensure(context.Background(), EnsureRequest{Mode: ModeBuild}, runner, lookup); !errors.Is(err, ErrUnpinnedFlake) {
		t.Fatalf("manifest without a flake accepted: %v", err)
	}
	if _, err := Ensure(context.Background(), EnsureRequest{Mode: ModeBuild, Flake: pinnedFlake()}, runner, func(string) (string, error) {
		return "", errors.New("not found in PATH")
	}); !errors.Is(err, ErrNixUnavailable) {
		t.Fatalf("missing nix not refused: %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("refusal still ran commands: %+v", runner.calls)
	}
}

func TestEnsureRefusesStepsNeedingElevatedRights(t *testing.T) {
	runner := &recordingRunner{}
	lookup := func(string) (string, error) { return "/fixture/bin/nix", nil }
	for _, profile := range []string{"", "relative/profile", "/nix/var/nix/profiles/system", "/nix/profile"} {
		_, err := Ensure(context.Background(), EnsureRequest{Mode: ModeInstall, Flake: pinnedFlake(), ProfileDir: profile}, runner, lookup)
		if !errors.Is(err, ErrRootRequired) {
			t.Fatalf("install profile %q not refused as needing elevated rights: %v", profile, err)
		}
	}
	if len(runner.calls) != 0 {
		t.Fatalf("refusal still ran commands: %+v", runner.calls)
	}
}

// TestEnsureHasNoElevatedInvocationPath scans the package sources for any
// invocation that would gain privileges. The check is deliberately dumb: the
// tokens must not appear in non-test sources at all, so a future change cannot
// quietly add one.
func TestEnsureHasNoElevatedInvocationPath(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	forbidden := []string{"sudo", "doas", "pkexec", "setuid", "Setuid", "SetUID", "su -c", "runas"}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, token := range forbidden {
			if strings.Contains(string(raw), token) {
				t.Fatalf("%s contains the elevated-invocation token %q", name, token)
			}
		}
	}
}
