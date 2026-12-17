package toolchain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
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

func TestLookNixResolvesTrustedProfileLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable fixture")
	}
	targetDir := fixturePath(t, "nix", "nix fixture")
	linkDir := t.TempDir()
	if err := os.Symlink(filepath.Join(targetDir, "nix"), filepath.Join(linkDir, "nix")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", linkDir)
	got, err := LookNix()
	if err != nil || got != filepath.Join(targetDir, "nix") {
		t.Fatalf("trusted nix link resolved to %q: %v", got, err)
	}
	if err := os.Chmod(linkDir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := LookNix(); err == nil {
		t.Fatal("nix in writable link parent accepted")
	}
}

func TestNativeRunnerUsesMinimalEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell fixture")
	}
	dir := t.TempDir()
	output := filepath.Join(dir, "environment")
	executable := filepath.Join(dir, "nix")
	script := "#!/bin/sh\nprintf '%s' \"${WORKER_SECRET-unset}\" > '" + output + "'\n"
	if err := os.WriteFile(executable, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WORKER_SECRET", "must-not-pass")
	if err := (NativeRunner{}).Run(context.Background(), executable); err != nil {
		t.Fatalf("nix fixture failed: %v", err)
	}
	if raw, err := os.ReadFile(output); err != nil || string(raw) != "unset" {
		t.Fatalf("unexpected worker secret output %q: %v", raw, err)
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

// TestEnsureInstallIsRepeatable: after the first install a nix profile is a
// symlink to its own generation link. Re-running the same install must work,
// while a symlink to anything else stays refused.
func TestEnsureInstallIsRepeatable(t *testing.T) {
	asWorkerUser(t, 4242)
	lookup := func(string) (string, error) { return "/fixture/bin/nix", nil }
	nixShaped := func(t *testing.T) (dir, profile string) {
		t.Helper()
		dir = t.TempDir()
		store := filepath.Join(t.TempDir(), "store-profile")
		if err := os.Mkdir(store, 0o700); err != nil {
			t.Fatal(err)
		}
		profile = filepath.Join(dir, "profile")
		if err := os.Symlink(store, filepath.Join(dir, "profile-2-link")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := os.Symlink("profile-2-link", profile); err != nil {
			t.Fatal(err)
		}
		return dir, profile
	}

	t.Run("generation link accepted", func(t *testing.T) {
		_, profile := nixShaped(t)
		runner := &recordingRunner{}
		if _, err := Ensure(context.Background(), EnsureRequest{Mode: ModeInstall, Flake: pinnedFlake(), ProfileDir: profile}, runner, lookup); err != nil {
			t.Fatalf("re-run into an existing nix profile refused: %v", err)
		}
		if len(runner.calls) != 1 {
			t.Fatalf("want one install call, got %+v", runner.calls)
		}
	})

	t.Run("generation link owned by another user", func(t *testing.T) {
		_, profile := nixShaped(t)
		previous := fileOwner
		fileOwner = func(info os.FileInfo) (uint32, bool) {
			if info.Name() == "profile-2-link" {
				return 4243, true
			}
			return 4242, true
		}
		t.Cleanup(func() { fileOwner = previous })
		if _, err := Ensure(context.Background(), EnsureRequest{Mode: ModeInstall, Flake: pinnedFlake(), ProfileDir: profile}, &recordingRunner{}, lookup); !errors.Is(err, ErrRootRequired) {
			t.Fatalf("foreign generation link not refused: %v", err)
		}
	})

	for name, dest := range map[string]string{
		"other directory": "../elsewhere/profile-2-link",
		"other profile":   "other-2-link",
		"not a link name": "profile-two-link",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "elsewhere"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, link := range []string{filepath.Join(dir, "elsewhere", "profile-2-link"), filepath.Join(dir, "other-2-link"), filepath.Join(dir, "profile-two-link")} {
				if err := os.Symlink(t.TempDir(), link); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			sub := filepath.Join(dir, "sub")
			if err := os.Mkdir(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			profile := filepath.Join(dir, "profile")
			if name == "other directory" {
				profile = filepath.Join(sub, "profile")
			}
			if err := os.Symlink(dest, profile); err != nil {
				t.Fatal(err)
			}
			runner := &recordingRunner{}
			if _, err := Ensure(context.Background(), EnsureRequest{Mode: ModeInstall, Flake: pinnedFlake(), ProfileDir: profile}, runner, lookup); !errors.Is(err, ErrRootRequired) {
				t.Fatalf("symlink to %s not refused: %v", dest, err)
			}
			if len(runner.calls) != 0 {
				t.Fatalf("refusal still ran commands: %+v", runner.calls)
			}
		})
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
