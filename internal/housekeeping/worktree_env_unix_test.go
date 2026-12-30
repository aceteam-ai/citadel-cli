//go:build linux || darwin

package housekeeping

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestGitReadDoesNotInheritCredentialEnvironment(t *testing.T) {
	bin := t.TempDir()
	git := filepath.Join(bin, "git")
	script := `#!/bin/sh
if [ -n "${CITADEL_TEST_SECRET-}" ] || [ -n "${AWS_SECRET_ACCESS_KEY-}" ] ||
   [ -n "${SSH_AUTH_SOCK-}" ] || [ -n "${GIT_TEST_SECRET-}" ] ||
   [ -n "${HOME-}" ]; then
  printf 'leaked\n'
else
  printf 'clean\n'
fi
`
	if err := os.WriteFile(git, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("CITADEL_TEST_SECRET", "synthetic-secret")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic-secret")
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "synthetic-socket"))
	t.Setenv("GIT_TEST_SECRET", "synthetic-secret")
	t.Setenv("HOME", t.TempDir())
	got, err := gitRead(context.Background(), t.TempDir(), 32, "status")
	if err != nil || got != "clean\n" {
		t.Fatalf("git child inherited unrelated environment: output=%q err=%v", got, err)
	}
}

func TestInspectWorktreeAcceptsSymlinkedParent(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	worktree := filepath.Join(real, "worktree")
	if err := os.MkdirAll(worktree, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, worktree, "init", "--initial-branch=main")
	gitFixture(t, worktree, "config", "user.name", "Fixture")
	gitFixture(t, worktree, "config", "user.email", "fixture@example.invalid")
	gitFixture(t, worktree, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(worktree, "tracked"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, worktree, "add", "tracked")
	gitFixture(t, worktree, "commit", "-m", "fixture")
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	got, err := InspectWorktree(context.Background(), filepath.Join(link, "worktree"))
	if err != nil {
		t.Fatalf("worktree under a symlinked parent refused: %v", err)
	}
	if got.Clean != Yes || got.FullyPushed != No {
		t.Fatalf("got %+v", got)
	}
	// A child directory reached through the same link is still not top level.
	if err := os.Mkdir(filepath.Join(worktree, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectWorktree(context.Background(), filepath.Join(link, "worktree", "child")); err == nil {
		t.Fatal("child directory accepted as worktree top level")
	}
}
