//go:build linux

package lanerun

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// scoreRepo is a synthetic source repository with one base commit and a bundle.
type scoreRepo struct {
	dir, base, bundle string
}

func gitRaw(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.test",
		"-c", "commit.gpgsign=false", "-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func buildScoreRepo(t *testing.T, files map[string]string) *scoreRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		skipOrFail(t, "git is not installed")
	}
	root := t.TempDir()
	r := &scoreRepo{dir: filepath.Join(root, "repo"), bundle: filepath.Join(root, "repo.bundle")}
	if err := os.Mkdir(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	gitRaw(t, r.dir, "init", "-q", "-b", "main")
	writeFiles(t, r.dir, files)
	gitRaw(t, r.dir, "add", "-A")
	gitRaw(t, r.dir, "commit", "-q", "-m", "base")
	r.base = strings.TrimSpace(string(gitRaw(t, r.dir, "rev-parse", "HEAD")))
	gitRaw(t, r.dir, "bundle", "create", r.bundle, "--all")
	if err := os.Chmod(r.bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	return r
}

// patch returns the unified diff of the given edits against the base commit and
// leaves the repository as it was.
func (r *scoreRepo) patch(t *testing.T, edits map[string]string, deletes ...string) []byte {
	t.Helper()
	for _, d := range deletes {
		if err := os.Remove(filepath.Join(r.dir, d)); err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, r.dir, edits)
	gitRaw(t, r.dir, "add", "-A")
	out := gitRaw(t, r.dir, "diff", "--cached", "--no-color", "--no-ext-diff", "--full-index")
	gitRaw(t, r.dir, "reset", "-q", "--hard", "HEAD")
	gitRaw(t, r.dir, "clean", "-fdq")
	return out
}

// recordingLauncher records every process a scoring run starts.
type recordingLauncher struct {
	inner Launcher
	mu    sync.Mutex
	specs []Spec
}

func (l *recordingLauncher) Start(s Spec) (Process, error) {
	l.mu.Lock()
	l.specs = append(l.specs, Spec{Path: s.Path, Args: append([]string(nil), s.Args...), Env: append([]string(nil), s.Env...), Dir: s.Dir})
	l.mu.Unlock()
	return l.inner.Start(s)
}

func (l *recordingLauncher) all() []Spec {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Spec(nil), l.specs...)
}

// isTestCommand tells a test command from a setup command by its subcommand.
func isTestCommand(s Spec) bool {
	return len(s.Args) > 0 && (s.Args[0] == "test" || s.Args[0] == "run")
}

func (l *recordingLauncher) testStarts() int {
	n := 0
	for _, s := range l.all() {
		if isTestCommand(s) {
			n++
		}
	}
	return n
}

// scriptedLauncher answers every command from a function and runs nothing.
type scriptedLauncher struct {
	mu    sync.Mutex
	calls int
	tests int
	reply func(testCall int, s Spec) (stdout string, code int)
}

type doneProcess struct{ code int }

func (p doneProcess) Wait() (ExitInfo, error) { return ExitInfo{Code: p.code}, nil }
func (p doneProcess) Kill() error             { return nil }

func (l *scriptedLauncher) Start(s Spec) (Process, error) {
	l.mu.Lock()
	l.calls++
	n := -1
	if isTestCommand(s) {
		n = l.tests
		l.tests++
	}
	l.mu.Unlock()
	out, code := "", 0
	if n >= 0 {
		out, code = l.reply(n, s)
	}
	if s.Stdout != nil {
		_, _ = s.Stdout.Write([]byte(out))
	}
	return doneProcess{code}, nil
}

// goEvents renders go test -json records for tests of the base package.
func goEvents(results map[string]string) string {
	var ids []string
	for id := range results {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var b strings.Builder
	for _, id := range ids {
		pkg, name, _ := strings.Cut(id, "::")
		pkgPath := "example.test/calc"
		if pkg != "." {
			pkgPath += "/" + pkg
		}
		fmt.Fprintf(&b, `{"Action":%q,"Package":%q,"Test":%q}`+"\n", results[id], pkgPath, name)
	}
	return b.String()
}

func searchPathFor(t *testing.T, dirs ...string) string {
	t.Helper()
	list := append([]string(nil), dirs...)
	for _, tool := range []string{"sh", "grep", "sha256sum", "sort", "env", "pwd", "cat", "printf", "echo", "ls"} {
		if p, err := exec.LookPath(tool); err == nil {
			list = append(list, filepath.Dir(p))
		}
	}
	return strings.Join(list, ":")
}

func jsonOf(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func score(t *testing.T, d ScoreDeps, p Profile, in ScoreInput) *ScoreRecord {
	t.Helper()
	rec, err := Score(context.Background(), d, p, in)
	if err != nil {
		t.Fatalf("Score: %v", err)
	}
	return rec
}

func isTrue(p *bool) bool  { return p != nil && *p }
func isFalse(p *bool) bool { return p != nil && !*p }
