package housekeeping

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func gitFixture(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git fixture failed: %v: %s", err, out)
	}
}

func TestInspectWorktreeHoldsUnknownAndLocalChanges(t *testing.T) {
	base := t.TempDir()
	worktree := filepath.Join(base, "worktree")
	if err := os.Mkdir(worktree, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, worktree, "init", "--initial-branch=main")
	gitFixture(t, worktree, "config", "user.name", "Fixture")
	gitFixture(t, worktree, "config", "user.email", "fixture@example.invalid")
	gitFixture(t, worktree, "config", "commit.gpgsign", "false")
	if err := os.WriteFile(filepath.Join(worktree, ".gitignore"), []byte("ignored\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "tracked"), []byte("first"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, worktree, "add", ".gitignore", "tracked")
	gitFixture(t, worktree, "commit", "-m", "fixture")

	check := func(clean, pushed State, reason string) {
		t.Helper()
		got, err := InspectWorktree(context.Background(), worktree)
		if err != nil {
			t.Fatal(err)
		}
		if got.Clean != clean || got.FullyPushed != pushed || got.Reason != reason {
			t.Fatalf("got %+v, want clean=%s pushed=%s reason=%s", got, clean, pushed, reason)
		}
	}
	check(Yes, No, "local_commits_not_on_remote_refs")

	bare := filepath.Join(base, "remote.git")
	if err := os.Mkdir(bare, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, bare, "init", "--bare")
	gitFixture(t, worktree, "remote", "add", "origin", bare)
	gitFixture(t, worktree, "push", "-u", "origin", "main")
	check(Yes, Unknown, "remote_reachability_unverified")
	gitFixture(t, worktree, "switch", "-c", "other")
	if err := os.WriteFile(filepath.Join(worktree, "tracked"), []byte("other branch"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, worktree, "commit", "-am", "unrelated local work")
	check(Yes, No, "local_commits_not_on_remote_refs")
	gitFixture(t, worktree, "switch", "main")
	check(Yes, Unknown, "remote_reachability_unverified")

	if err := os.WriteFile(filepath.Join(worktree, "tracked"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	check(No, Unknown, "worktree_not_clean")
	gitFixture(t, worktree, "restore", "tracked")
	if err := os.WriteFile(filepath.Join(worktree, "ignored"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	check(No, Unknown, "worktree_not_clean")
	if err := os.Remove(filepath.Join(worktree, "ignored")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "untracked"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	check(No, Unknown, "worktree_not_clean")
}

func TestInspectWorktreeRefusesUntrustedRoots(t *testing.T) {
	base := t.TempDir()
	if _, err := InspectWorktree(context.Background(), base); err != ErrWorktreeInspect {
		t.Fatalf("non-repository: got %v", err)
	}
	if _, err := InspectWorktree(context.Background(), "relative"); err != ErrWorktreeInspect {
		t.Fatalf("relative path: got %v", err)
	}
	if _, err := InspectWorktree(context.Background(), ""); err != ErrWorktreeInspect {
		t.Fatalf("empty path: got %v", err)
	}
	gitFixture(t, base, "init")
	child := filepath.Join(base, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectWorktree(context.Background(), child); err != ErrWorktreeInspect {
		t.Fatalf("child directory: got %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(base, link); err == nil {
		for _, path := range []string{link, link + string(os.PathSeparator), link + string(os.PathSeparator) + "."} {
			if _, err := InspectWorktree(context.Background(), path); err != ErrWorktreeInspect {
				t.Fatalf("symlink root %q: got %v", path, err)
			}
		}
	}
}

func TestInspectWorktreeRejectsHiddenTrackedChanges(t *testing.T) {
	for _, flag := range []string{"--assume-unchanged", "--skip-worktree"} {
		t.Run(flag, func(t *testing.T) {
			worktree := t.TempDir()
			gitFixture(t, worktree, "init", "--initial-branch=main")
			gitFixture(t, worktree, "config", "user.name", "Fixture")
			gitFixture(t, worktree, "config", "user.email", "fixture@example.invalid")
			gitFixture(t, worktree, "config", "commit.gpgsign", "false")
			file := filepath.Join(worktree, "tracked")
			if err := os.WriteFile(file, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			gitFixture(t, worktree, "add", "tracked")
			gitFixture(t, worktree, "commit", "-m", "fixture")
			gitFixture(t, worktree, "update-index", flag, "tracked")
			if err := os.WriteFile(file, []byte("changed tracked content"), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := InspectWorktree(context.Background(), worktree)
			if err != nil {
				t.Fatal(err)
			}
			if got.Clean != No || got.FullyPushed != Unknown || got.Reason != "worktree_index_flags" {
				t.Fatalf("hidden tracked change reported safe: %+v", got)
			}
		})
	}
}
