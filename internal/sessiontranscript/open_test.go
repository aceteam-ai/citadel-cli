//go:build linux || darwin

package sessiontranscript

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func put(t *testing.T, home, rel, body string) string {
	t.Helper()
	p := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func tailText(t *testing.T, f *File, harness string) []string {
	t.Helper()
	r, err := NewReader(harness, testID, f)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return turnsOf(p)
}

func TestTranscriptOpensOnlyTheNamedSession(t *testing.T) {
	home := t.TempDir()
	put(t, home, ".claude/projects/-work-app/"+testID+".jsonl", claudeText(1, "user", "mine"))
	// Another session in the same directory must never be opened: it is
	// unreadable, so any open would fail the lookup.
	other := put(t, home, ".claude/projects/-work-app/"+testOtherID+".jsonl", claudeText(1, "user", "someone else"))
	if err := os.Chmod(other, 0); err != nil {
		t.Fatal(err)
	}
	f, err := OpenSession(home, os.Getuid(), "claude", testID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := tailText(t, f, "claude"); strings.Join(got, ",") != "mine" {
		t.Fatalf("read %v", got)
	}
	if _, err := OpenSession(home, os.Getuid(), "claude", "11111111-2222-4333-8444-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
}

func TestTranscriptRefusesCredentialAndNonSessionFiles(t *testing.T) {
	home := t.TempDir()
	put(t, home, ".claude/projects/-work-app/"+testID+".jsonl", claudeText(1, "user", "ok"))
	put(t, home, ".claude/.credentials.json", `{"accessToken":"PLANTED-CRED"}`)
	put(t, home, ".claude/projects/-work-app/.credentials.json", `{"accessToken":"PLANTED-CRED"}`)
	put(t, home, ".codex/auth.json", `{"tokens":"PLANTED-AUTH"}`)
	put(t, home, ".codex/sessions/2026/11/05/auth.json", `{"tokens":"PLANTED-AUTH"}`)
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, c := range []struct{ harness, rel string }{
		{"claude", ".claude/.credentials.json"},
		{"claude", ".claude/projects/-work-app/.credentials.json"},
		{"claude", ".claude/projects/-work-app/" + testOtherID + ".jsonl"},
		{"claude", ".claude/projects/../.credentials.json"},
		{"claude", ".claude/projects/-work-app/nested/" + testID + ".jsonl"},
		{"codex", ".codex/auth.json"},
		{"codex", ".codex/sessions/2026/11/05/auth.json"},
		{"codex", ".codex/sessions/2026/11/05/rollout-2026-11-05T01-02-03-" + testOtherID + ".jsonl"},
	} {
		if f, err := openAllowed(root, os.Getuid(), c.harness, testID, c.rel); !errors.Is(err, ErrRefused) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("%s %s not refused: %v", c.harness, c.rel, err)
		}
	}
	// An identifier that names an auth file never reaches the file system.
	for _, id := range []string{"auth", "../auth", ".credentials", "auth.json", ""} {
		if _, err := OpenSession(home, os.Getuid(), "claude", id); !errors.Is(err, ErrRefused) {
			t.Fatalf("id %q: %v", id, err)
		}
	}
	if _, err := OpenSession(home, os.Getuid(), "gemini", testID); !errors.Is(err, ErrHarness) {
		t.Fatal("unsupported harness accepted")
	}
}

func TestTranscriptRefusesSymlinkEscapes(t *testing.T) {
	outside := t.TempDir()
	put(t, outside, "stolen.jsonl", claudeText(1, "user", "PLANTED-OUTSIDE"))
	home := t.TempDir()
	// A symlinked transcript leaf.
	if err := os.MkdirAll(filepath.Join(home, ".claude/projects/leaf"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "stolen.jsonl"), filepath.Join(home, ".claude/projects/leaf", testID+".jsonl")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSession(home, os.Getuid(), "claude", testID); !errors.Is(err, ErrRefused) {
		t.Fatalf("leaf symlink: %v", err)
	}
	// A symlinked project directory.
	home2 := t.TempDir()
	put(t, outside, "dir/"+testID+".jsonl", claudeText(1, "user", "PLANTED-OUTSIDE"))
	if err := os.MkdirAll(filepath.Join(home2, ".claude/projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "dir"), filepath.Join(home2, ".claude/projects/linked")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSession(home2, os.Getuid(), "claude", testID); !errors.Is(err, ErrRefused) {
		t.Fatalf("directory symlink: %v", err)
	}
	// A symlinked harness root.
	home3 := t.TempDir()
	put(t, outside, "projects/slug/"+testID+".jsonl", claudeText(1, "user", "PLANTED-OUTSIDE"))
	if err := os.MkdirAll(filepath.Join(home3, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "projects"), filepath.Join(home3, ".claude/projects")); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenSession(home3, os.Getuid(), "claude", testID); err == nil {
		f.Close()
		t.Fatal("symlinked projects root was followed")
	}
	// Codex: a symlinked rollout file.
	home4 := t.TempDir()
	day := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	id := v7ID(day, 1)
	put(t, outside, "rollout.jsonl", codexMsg(1, "user", "PLANTED-OUTSIDE"))
	if err := os.MkdirAll(filepath.Join(home4, ".codex/sessions/2026/11/05"), 0o700); err != nil {
		t.Fatal(err)
	}
	name := "rollout-2026-11-05T12-00-00-" + id + ".jsonl"
	if err := os.Symlink(filepath.Join(outside, "rollout.jsonl"), filepath.Join(home4, ".codex/sessions/2026/11/05", name)); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSession(home4, os.Getuid(), "codex", id); !errors.Is(err, ErrRefused) {
		t.Fatalf("codex symlink: %v", err)
	}
}

func TestTranscriptAmbiguousIdentifierIsRefused(t *testing.T) {
	home := t.TempDir()
	put(t, home, ".claude/projects/a/"+testID+".jsonl", claudeText(1, "user", "one"))
	put(t, home, ".claude/projects/b/"+testID+".jsonl", claudeText(1, "user", "two"))
	if _, err := OpenSession(home, os.Getuid(), "claude", testID); !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("ambiguous: %v", err)
	}
}

func v7ID(at time.Time, n int) string {
	ms := at.UnixMilli()
	return fmt.Sprintf("%08x-%04x-7000-8000-%012x", ms>>16, ms&0xffff, n)
}

func TestTranscriptCodexLookupByIdentifier(t *testing.T) {
	home := t.TempDir()
	at := time.Date(2026, 11, 5, 23, 30, 0, 0, time.UTC)
	id := v7ID(at, 7)
	// The rollout is filed under the next local day, as a skewed clock would.
	put(t, home, ".codex/sessions/2026/11/06/rollout-2026-11-06T00-30-00-"+id+".jsonl", codexHead("0.158.0")+codexMsg(1, "user", "found by date"))
	put(t, home, ".codex/sessions/2026/11/06/rollout-2026-11-06T00-30-00-"+testOtherID+".jsonl", codexMsg(1, "user", "other"))
	f, err := OpenSession(home, os.Getuid(), "codex", id)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := NewReader("codex", id, f)
	p, err := r.Tail(context.Background())
	f.Close()
	if err != nil || strings.Join(turnsOf(p), ",") != "found by date" {
		t.Fatalf("%v %v", turnsOf(p), err)
	}
	// A non-v7 identifier falls back to a bounded walk of date directory names.
	put(t, home, ".codex/sessions/2025/01/02/rollout-2025-01-02T03-04-05-"+testID+".jsonl", codexMsg(1, "user", "walked"))
	g, err := OpenSession(home, os.Getuid(), "codex", testID)
	if err != nil {
		t.Fatal(err)
	}
	g.Close()
	if _, err := OpenSession(home, os.Getuid(), "codex", "11111111-2222-4333-8444-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("codex missing: %v", err)
	}
}

type countingSource struct {
	Source
	read int64
}

func (c *countingSource) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.Source.ReadAt(p, off)
	c.read += int64(n)
	return n, err
}

func TestTranscriptSparseGigabyteFileReadsOnlyTheTail(t *testing.T) {
	home := t.TempDir()
	path := put(t, home, ".claude/projects/big/"+testID+".jsonl", "")
	var tail strings.Builder
	for i := 0; i < 80; i++ {
		tail.WriteString(claudeText(i, "assistant", fmt.Sprintf("big-%02d", i)))
	}
	const size = int64(1) << 30
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Truncate and write once at the end: the file stays sparse.
	if err := f.Truncate(size); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(tail.String()), size-int64(tail.Len())); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	file, err := OpenSession(home, os.Getuid(), "claude", testID)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if got, _ := file.Size(); got != size {
		t.Fatalf("size %d", got)
	}
	cs := &countingSource{Source: file}
	r, _ := NewReader("claude", testID, cs)
	p, err := r.Tail(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Turns) != MaxPageTurns || p.Turns[49].Text != "big-79" {
		t.Fatalf("turns %d", len(p.Turns))
	}
	if cs.read > 1<<20 {
		t.Fatalf("read %d bytes of a %d byte file", cs.read, size)
	}
}
