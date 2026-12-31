//go:build linux

package declaredsession

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const aceEntry = "name: ace\nharness: codex\ncommand: [codex]\ncwd: /tmp\nenv:\n  ACETEAM_SESSION_NAME: ace\n"

func addFixtureStore(t *testing.T) *Store {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("supported storage fixture requires an unprivileged owner")
	}
	store, err := OpenStore(privateFixtureDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestAddDeclarationCreatesFile(t *testing.T) {
	store := addFixtureStore(t)
	added, err := store.AddDeclaration([]byte(aceEntry))
	if err != nil {
		t.Fatal(err)
	}
	if added.Name != "ace" || added.Harness != "codex" || added.Env["ACETEAM_SESSION_NAME"] != "ace" || !added.AceTeam.Register || added.Revision == "" {
		t.Fatalf("added = %+v", added)
	}
	info, err := os.Stat(filepath.Join(store.NodeDir(), "sessions.yaml"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("file mode: %v %v", info, err)
	}
	snapshot, err := store.LoadConfig()
	if err != nil || len(snapshot.Sessions) != 1 {
		t.Fatalf("reload: %+v %v", snapshot, err)
	}
	if got, _ := snapshot.Lookup("ace"); got.Revision != added.Revision {
		t.Fatal("reloaded revision differs from the returned one")
	}
}

func TestAddDeclarationKeepsExistingEntries(t *testing.T) {
	store := addFixtureStore(t)
	existing := "remote_search: true\nsessions:\n  - name: build\n    harness: claude-code\n    command: [claude]\n    cwd: /tmp\n"
	path := filepath.Join(store.NodeDir(), "sessions.yaml")
	if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := store.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddDeclaration([]byte(aceEntry)); err != nil {
		t.Fatal(err)
	}
	after, err := store.LoadConfig()
	if err != nil || len(after.Sessions) != 2 || !after.RemoteSearchEnabled() {
		t.Fatalf("after: %+v %v", after, err)
	}
	old, _ := before.Lookup("build")
	kept, ok := after.Lookup("build")
	if !ok || kept.Revision != old.Revision {
		t.Fatal("existing declaration changed")
	}
}

func TestAddDeclarationRefusals(t *testing.T) {
	store := addFixtureStore(t)
	if _, err := store.AddDeclaration([]byte(aceEntry)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.NodeDir(), "sessions.yaml")
	written, _ := os.ReadFile(path)
	if _, err := store.AddDeclaration([]byte(aceEntry)); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	for _, bad := range []string{
		"",
		"name: ace2\nharness: codex\ncommand: [codex]\ncwd: relative\n",
		"name: ace2\nharness: codex\ncommand: [codex]\ncwd: /tmp\nunknown: 1\n",
		"name: ace2\nharness: codex\ncommand: [codex]\ncwd: /tmp\nenv:\n  ACETEAM_API_KEY: x\n",
		"- not a mapping\n",
	} {
		if _, err := store.AddDeclaration([]byte(bad)); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if now, _ := os.ReadFile(path); string(now) != string(written) {
		t.Fatal("a refused add changed the file")
	}
	// A file that does not load is never rewritten.
	if err := os.WriteFile(path, []byte("sessions: oops\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddDeclaration([]byte(strings.Replace(aceEntry, "ace\n", "ace2\n", 1))); !errors.Is(err, ErrConfig) {
		t.Fatalf("broken file: %v", err)
	}
	if now, _ := os.ReadFile(path); string(now) != "sessions: oops\n" {
		t.Fatal("broken file rewritten")
	}
}
