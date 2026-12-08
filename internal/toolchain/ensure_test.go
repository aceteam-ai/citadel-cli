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

// asWorkerUser pins the ensure seams to a non-root worker uid so the tests do
// not depend on the uid running them (CI may be root).
func asWorkerUser(t *testing.T, uid int) {
	t.Helper()
	previousUID, previousOwner := effectiveUID, fileOwner
	effectiveUID = func() int { return uid }
	fileOwner = func(os.FileInfo) (uint32, bool) { return uint32(uid), true }
	t.Cleanup(func() { effectiveUID, fileOwner = previousUID, previousOwner })
}

func TestEnsureRunsOnlyThePinnedFlakeReference(t *testing.T) {
	asWorkerUser(t, 4242)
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
	asWorkerUser(t, 4242)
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
	asWorkerUser(t, 4242)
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

func TestEnsureRefusesRootAndUnsafeProfileOwnership(t *testing.T) {
	lookup := func(string) (string, error) { return "/fixture/bin/nix", nil }
	runner := &recordingRunner{}

	t.Run("root", func(t *testing.T) {
		previous := effectiveUID
		effectiveUID = func() int { return 0 }
		t.Cleanup(func() { effectiveUID = previous })
		if _, err := Ensure(context.Background(), EnsureRequest{Mode: ModeBuild, Flake: pinnedFlake()}, runner, lookup); !errors.Is(err, ErrRootRequired) {
			t.Fatalf("root was not refused: %v", err)
		}
	})

	t.Run("foreign profile owner", func(t *testing.T) {
		asWorkerUser(t, 4242)
		previous := fileOwner
		fileOwner = func(os.FileInfo) (uint32, bool) { return 4243, true }
		t.Cleanup(func() { fileOwner = previous })
		profile := filepath.Join(t.TempDir(), "profile")
		if _, err := Ensure(context.Background(), EnsureRequest{Mode: ModeInstall, Flake: pinnedFlake(), ProfileDir: profile}, runner, lookup); !errors.Is(err, ErrRootRequired) {
			t.Fatalf("foreign-owned profile was not refused: %v", err)
		}
	})

	t.Run("symlinked profile", func(t *testing.T) {
		asWorkerUser(t, 4242)
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		if err := os.Mkdir(target, 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := Ensure(context.Background(), EnsureRequest{Mode: ModeInstall, Flake: pinnedFlake(), ProfileDir: link}, runner, lookup); !errors.Is(err, ErrRootRequired) {
			t.Fatalf("symlinked profile was not refused: %v", err)
		}
	})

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
