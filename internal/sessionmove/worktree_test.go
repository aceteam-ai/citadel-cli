package sessionmove

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func testGit(t *testing.T) Git {
	t.Helper()
	g, err := NewGit()
	if err != nil {
		t.Skip("git not installed")
	}
	return g
}

// sh runs git as the test's own user, with an identity for commits.
func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid",
		"-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture builds a bare origin and a source checkout tracking origin/main with
// one pushed commit. Returns origin and the source path.
func fixture(t *testing.T) (origin, src string) {
	t.Helper()
	root := t.TempDir()
	origin = filepath.Join(root, "origin.git")
	sh(t, root, "init", "--bare", "--quiet", origin)
	src = filepath.Join(root, "sourcenode", "repo")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, root, "clone", "--quiet", origin, src)
	write(t, filepath.Join(src, "README.md"), []byte("hello\n"))
	write(t, filepath.Join(src, "gone.txt"), []byte("to be deleted\n"))
	write(t, filepath.Join(src, "img.bin"), []byte{0, 1, 2, 3, 0xff, 0})
	sh(t, src, "add", ".")
	sh(t, src, "commit", "--quiet", "-m", "base")
	sh(t, src, "push", "--quiet", "origin", "HEAD:main")
	sh(t, src, "branch", "--quiet", "--set-upstream-to=origin/main", "main")
	return origin, src
}

func statusSet(t *testing.T, dir string) []string {
	t.Helper()
	lines := strings.Split(sh(t, dir, "status", "--porcelain=v1", "--untracked-files=all"), "\n")
	sort.Strings(lines)
	return lines
}

func TestMoveWorktreeBetweenTwoNodesWithUnpushedCommitsAndDirtyFiles(t *testing.T) {
	g := testGit(t)
	ctx := context.Background()
	origin, src := fixture(t)

	// Two unpushed commits, one adding a binary file.
	write(t, filepath.Join(src, "a.go"), []byte("package a\n"))
	sh(t, src, "add", "a.go")
	sh(t, src, "commit", "--quiet", "-m", "unpushed one")
	write(t, filepath.Join(src, "blob.dat"), []byte{9, 0, 8, 0, 7})
	sh(t, src, "add", "blob.dat")
	sh(t, src, "commit", "--quiet", "-m", "unpushed two")
	// Dirty: modified tracked text, modified tracked binary, deleted tracked,
	// staged new file, untracked new file in a new directory.
	write(t, filepath.Join(src, "README.md"), []byte("hello\nedited\n"))
	write(t, filepath.Join(src, "img.bin"), []byte{0, 1, 2, 3, 0xfe, 0, 0x42})
	if err := os.Remove(filepath.Join(src, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(src, "staged.txt"), []byte("staged\n"))
	sh(t, src, "add", "staged.txt")
	write(t, filepath.Join(src, "notes", "draft.md"), []byte("untracked\n"))
	indexBefore, _ := os.ReadFile(filepath.Join(src, ".git", "index"))
	statusBefore := statusSet(t, src)

	snap, err := CaptureWorktree(ctx, g, src)
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	m := snap.Manifest
	if m.Branch != "main" || m.Upstream != "origin/main" || m.Remote != "origin" || m.Ahead != 2 || m.Repo != origin {
		t.Fatalf("manifest = %+v", m)
	}
	if m.Head != sh(t, src, "rev-parse", "HEAD") || m.Base != sh(t, src, "rev-parse", "origin/main") {
		t.Fatalf("manifest head/base = %+v", m)
	}
	if len(snap.Bundle) == 0 || len(snap.Diff) == 0 {
		t.Fatal("expected a bundle and a diff")
	}
	// Capture must not touch the source's index or status.
	if indexAfter, _ := os.ReadFile(filepath.Join(src, ".git", "index")); !bytes.Equal(indexBefore, indexAfter) {
		t.Fatal("capture modified the source index")
	}

	// The target node: its own directory, a clone of the shared origin. The
	// unpushed commits exist only in the snapshot.
	dest := filepath.Join(t.TempDir(), "targetnode", "repo")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RestoreWorktree(ctx, g, snap, dest, origin); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := sh(t, dest, "rev-parse", "HEAD"); got != m.Head {
		t.Fatalf("head = %s, want %s", got, m.Head)
	}
	if got := sh(t, dest, "symbolic-ref", "--short", "HEAD"); got != "main" {
		t.Fatalf("branch = %s", got)
	}
	if got := sh(t, dest, "rev-list", "--count", "@{u}..HEAD"); got != "2" {
		t.Fatalf("ahead = %s", got)
	}
	for _, rel := range []string{"README.md", "img.bin", "staged.txt", "notes/draft.md", "a.go", "blob.dat"} {
		want, _ := os.ReadFile(filepath.Join(src, rel))
		got, err := os.ReadFile(filepath.Join(dest, rel))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s differs: %v", rel, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dest, "gone.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("deleted file came back")
	}
	// The staged file restores as an untracked file; everything else matches.
	want := map[string]bool{}
	for _, l := range statusBefore {
		want[strings.Replace(l, "A  staged.txt", "?? staged.txt", 1)] = true
	}
	for _, l := range statusSet(t, dest) {
		if !want[l] {
			t.Fatalf("unexpected status line %q in %v (source %v)", l, statusSet(t, dest), statusBefore)
		}
	}
	if len(statusSet(t, dest)) != len(statusBefore) {
		t.Fatalf("status %v, source %v", statusSet(t, dest), statusBefore)
	}
	if entries, _ := filepath.Glob(filepath.Join(dest, ".git", "sessionmove.*")); len(entries) != 0 {
		t.Fatalf("temporary payloads left behind: %v", entries)
	}
}

func TestCleanWorktreeHasNoPayloads(t *testing.T) {
	g := testGit(t)
	origin, src := fixture(t)
	snap, err := CaptureWorktree(context.Background(), g, src)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Manifest.Ahead != 0 || len(snap.Bundle) != 0 || len(snap.Diff) != 0 {
		t.Fatalf("clean snapshot = %+v", snap.Manifest)
	}
	dest := filepath.Join(t.TempDir(), "repo")
	if err := RestoreWorktree(context.Background(), g, snap, dest, origin); err != nil {
		t.Fatal(err)
	}
	if out := sh(t, dest, "status", "--porcelain"); out != "" {
		t.Fatalf("restored clean tree is dirty: %q", out)
	}
}

func TestNoUpstreamBundlesWholeHistoryAndRestoresWithoutClone(t *testing.T) {
	g := testGit(t)
	src := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, src, "init", "--quiet")
	write(t, filepath.Join(src, "x.txt"), []byte("x\n"))
	sh(t, src, "add", ".")
	sh(t, src, "commit", "--quiet", "-m", "one")
	write(t, filepath.Join(src, "x.txt"), []byte("x\ny\n"))
	snap, err := CaptureWorktree(context.Background(), g, src)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Manifest.Base != "" || snap.Manifest.Ahead != 1 || snap.Manifest.Repo != "" {
		t.Fatalf("manifest = %+v", snap.Manifest)
	}
	dest := filepath.Join(t.TempDir(), "repo")
	if err := RestoreWorktree(context.Background(), g, snap, dest, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dest, "x.txt")); string(got) != "x\ny\n" {
		t.Fatalf("x.txt = %q", got)
	}
}

func TestSnapshotNeverCarriesACredentialFile(t *testing.T) {
	g := testGit(t)
	cases := []struct {
		name   string
		mutate func(t *testing.T, src string)
	}{
		{"dirty env file", func(t *testing.T, src string) { write(t, filepath.Join(src, ".env"), []byte("TOKEN=x\n")) }},
		{"dirty harness sign-in", func(t *testing.T, src string) {
			write(t, filepath.Join(src, "home", ".claude", ".credentials.json"), []byte("{}"))
		}},
		{"dirty ssh key", func(t *testing.T, src string) { write(t, filepath.Join(src, "keys", "id_ed25519"), []byte("k")) }},
		{"unpushed codex auth", func(t *testing.T, src string) {
			write(t, filepath.Join(src, "cfg", "auth.json"), []byte("{}"))
			sh(t, src, "add", ".")
			sh(t, src, "commit", "--quiet", "-m", "oops")
		}},
		{"private key content", func(t *testing.T, src string) {
			write(t, filepath.Join(src, "notes.txt"), []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, src := fixture(t)
			tc.mutate(t, src)
			if _, err := CaptureWorktree(context.Background(), g, src); !errors.Is(err, ErrCredentialFile) {
				t.Fatalf("err = %v, want ErrCredentialFile", err)
			}
		})
	}
}

func TestSnapshotPayloadScanFindsNoCredentialPath(t *testing.T) {
	g := testGit(t)
	_, src := fixture(t)
	// An ignored credential file stays behind and is not named anywhere.
	write(t, filepath.Join(src, ".gitignore"), []byte(".env\n"))
	write(t, filepath.Join(src, ".env"), []byte("TOKEN=sentinel-value\n"))
	write(t, filepath.Join(src, "work.txt"), []byte("work\n"))
	snap, err := CaptureWorktree(context.Background(), g, src)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(snap.Diff, []byte("sentinel-value")) || bytes.Contains(snap.Diff, []byte("b/.env")) {
		t.Fatal("ignored credential file reached the diff")
	}
}

func TestRepoURLUserinfoIsDropped(t *testing.T) {
	cases := map[string]string{
		"https://user:secret@example.invalid/o/r.git?x=1": "https://example.invalid/o/r.git",
		"git@example.invalid:o/r.git":                     "git@example.invalid:o/r.git",
		"/srv/git/r.git":                                  "/srv/git/r.git",
	}
	for in, want := range cases {
		if got := RedactRepoURL(in); got != want {
			t.Errorf("RedactRepoURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRestoreRefusesTamperedPayloadAndRemovesNothingItDidNotCreate(t *testing.T) {
	g := testGit(t)
	origin, src := fixture(t)
	write(t, filepath.Join(src, "README.md"), []byte("changed\n"))
	snap, err := CaptureWorktree(context.Background(), g, src)
	if err != nil {
		t.Fatal(err)
	}
	bad := *snap
	bad.Diff = append([]byte(nil), snap.Diff...)
	bad.Diff[len(bad.Diff)-2] ^= 1
	dest := filepath.Join(t.TempDir(), "repo")
	if err := RestoreWorktree(context.Background(), g, &bad, dest, origin); !errors.Is(err, ErrSnapshotMismatch) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("restore created the destination for a refused snapshot")
	}

	existing := t.TempDir()
	if err := RestoreWorktree(context.Background(), g, snap, existing, origin); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(existing); err != nil {
		t.Fatal("restore removed a directory it did not create")
	}
}

func TestRestoreCleansUpWhenBaseIsMissing(t *testing.T) {
	g := testGit(t)
	_, src := fixture(t)
	write(t, filepath.Join(src, "a.txt"), []byte("a\n"))
	sh(t, src, "add", ".")
	sh(t, src, "commit", "--quiet", "-m", "ahead")
	snap, err := CaptureWorktree(context.Background(), g, src)
	if err != nil {
		t.Fatal(err)
	}
	// A different repository that does not hold the base.
	other := filepath.Join(t.TempDir(), "other.git")
	sh(t, filepath.Dir(other), "init", "--bare", "--quiet", other)
	dest := filepath.Join(t.TempDir(), "repo")
	if err := RestoreWorktree(context.Background(), g, snap, dest, other); err == nil {
		t.Fatal("restore succeeded without the base")
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed restore left its directory")
	}
}

func TestCaptureRefusesMergeInProgress(t *testing.T) {
	g := testGit(t)
	_, src := fixture(t)
	head := sh(t, src, "rev-parse", "HEAD")
	write(t, filepath.Join(src, ".git", "MERGE_HEAD"), []byte(head+"\n"))
	if _, err := CaptureWorktree(context.Background(), g, src); !errors.Is(err, ErrOperationInProgress) {
		t.Fatalf("err = %v", err)
	}
}

func TestIsCredentialPath(t *testing.T) {
	for p, want := range map[string]bool{
		".env": true, "a/.env.local": true, ".env.example": false, "srv/tls.PEM": true,
		"x/.netrc": true, "main.go": false, "docs/credentials.md": false, "k/id_rsa": true,
	} {
		if got := IsCredentialPath(p); got != want {
			t.Errorf("IsCredentialPath(%q) = %v, want %v", p, got, want)
		}
	}
}
