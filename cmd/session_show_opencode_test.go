//go:build linux || darwin

package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/aceteam-ai/citadel-cli/internal/laneinventory"
	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

const showOpencodeID = "ses_0123456789abcdefABCDEFGHIJ"

// opencodeFixtureHome builds a synthetic opencode database (the schema in
// internal/sessiontranscript/testdata/opencode, opencode v1.19.6) in a
// temporary home, with one reasoning-only message and one with a secret.
func opencodeFixtureHome(t *testing.T) string {
	t.Helper()
	ddl, err := os.ReadFile("../internal/sessiontranscript/testdata/opencode/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Credentials beside the database must never be opened.
	if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"token":"PLANTED-CRED"}`), 0); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "opencode.db")+"?_pragma=journal_mode(wal)&_pragma=synchronous(off)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(string(ddl))
	exec("INSERT INTO session (id, project_id, slug, directory, title, version, time_created, time_updated) VALUES (?, 'p', 's', '/w', 'TITLE-SENTINEL', '1.19.6', 1, 1)", showOpencodeID)
	add := func(i int, role string, parts ...map[string]any) {
		id := fmt.Sprintf("msg_%08d", i)
		data := `{"role":"user","time":{"created":1}}`
		if role == "assistant" {
			data = `{"role":"assistant","time":{"created":1,"completed":2}}`
		}
		exec("INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, 1, ?)", id, showOpencodeID, 1000+i, data)
		for j, p := range parts {
			raw, _ := json.Marshal(p)
			exec("INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, 1, 1, ?)", fmt.Sprintf("prt_%08d_%d", i, j), id, showOpencodeID, string(raw))
		}
	}
	add(1, "user", map[string]any{"type": "text", "text": "What does main.go do?"})
	add(2, "assistant",
		map[string]any{"type": "reasoning", "text": "REASONING-SENTINEL", "time": map[string]any{"start": 1}},
		map[string]any{"type": "text", "text": "I will read main.go."},
		map[string]any{"type": "tool", "callID": "c1", "tool": "read", "state": map[string]any{"status": "completed", "input": map[string]any{"filePath": "/w/main.go"}, "output": "package main", "title": "t", "metadata": map[string]any{}, "time": map[string]any{"start": 1, "end": 2}}})
	add(3, "assistant", map[string]any{"type": "text", "text": "It defines an empty main function."})
	add(4, "user", map[string]any{"type": "text", "text": "Thanks. Authorization: Bearer zzzzzzzzzzzzzzzzzzzzzzzzzz"})
	return home
}

func showOpencode(t *testing.T, home string, panes []laneinventory.Pane, args ...string) (string, error) {
	t.Helper()
	dir := "fixture-node"
	command := newSessionShowCommand(&dir, func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		return sessiontranscript.OpenReader(home, os.Getuid(), harness, id)
	}, func(context.Context, string) (laneinventory.Report, error) {
		return laneinventory.Report{Panes: panes}, nil
	})
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(io.Discard)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

func TestSessionShowPrintsABoundOpencodeLane(t *testing.T) {
	home := opencodeFixtureHome(t)
	panes := []laneinventory.Pane{
		{Target: "%1", DeclaredSession: "oc-lane", Harness: "opencode", ThreadID: showOpencodeID},
		{Target: "%2", DeclaredSession: "oc-unbound", Harness: "opencode"},
		// An opencode id on a pane of another harness binds nothing.
		{Target: "%3", DeclaredSession: "claude-lane", Harness: "claude", ThreadID: showOpencodeID},
		// The id is case sensitive: a case folded copy is another id.
		{Target: "%4", DeclaredSession: "oc-folded", Harness: "opencode", ThreadID: strings.ToLower(showOpencodeID)},
	}
	out, err := showOpencode(t, home, panes, "oc-lane")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"opencode session " + showOpencodeID, "user: What does main.go do?", "assistant: I will read main.go.", "call: read", "result (12 bytes)", "assistant: It defines an empty main function.", "user: Thanks."} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	for _, banned := range []string{"REASONING-SENTINEL", "PLANTED-CRED", "TITLE-SENTINEL", "zzzzzzzzzzzz"} {
		if strings.Contains(out, banned) {
			t.Fatalf("output contains %q:\n%s", banned, out)
		}
	}
	raw, err := showOpencode(t, home, panes, "oc-lane", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Page struct {
			Harness        string `json:"harness"`
			SessionID      string `json:"session_id"`
			AdapterVersion string `json:"adapter_version"`
			Degraded       bool   `json:"degraded"`
			Cursor         string `json:"cursor"`
			Newer          string `json:"newer_cursor"`
			Turns          []struct {
				Role string `json:"role"`
			} `json:"turns"`
		} `json:"page"`
		Index struct {
			Harness string `json:"harness"`
			Turns   int    `json:"turns"`
		} `json:"index"`
	}
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatal(err)
	}
	if res.Page.Harness != "opencode" || res.Page.SessionID != showOpencodeID || res.Page.AdapterVersion != "opencode/1" || res.Page.Degraded ||
		len(res.Page.Turns) != 4 || res.Index.Harness != "opencode" || res.Index.Turns != 4 || !strings.HasPrefix(res.Page.Newer, "o1.") {
		t.Fatalf("result %s", raw)
	}
	// The forward cursor from a page is accepted by --after.
	if _, err := showOpencode(t, home, panes, "oc-lane", "--after", res.Page.Newer); err != nil {
		t.Fatalf("--after: %v", err)
	}
	if _, err := showOpencode(t, home, panes, "oc-lane", "--before", "t1.4.l.deadbeef"); !errors.Is(err, sessiontranscript.ErrCursor) {
		t.Fatalf("a file cursor for a database lane: %v", err)
	}
	if _, err := showOpencode(t, home, panes, "oc-unbound"); !errors.Is(err, errLaneUnbound) {
		t.Fatalf("unbound lane: %v", err)
	}
	if _, err := showOpencode(t, home, panes, "claude-lane"); !errors.Is(err, errLaneUnbound) {
		t.Fatalf("opencode id on a claude pane: %v", err)
	}
	if _, err := showOpencode(t, home, panes, "oc-folded"); !errors.Is(err, errTranscriptRead) {
		t.Fatalf("case folded id read something: %v", err)
	}
}

// The inventory's resolver and the reader meet at one session: a pane observed
// running opencode with --session resolves to that exact id, a job bound to
// another process in the pane does not, and the id is never case folded.
func TestOpencodeLaneResolvesThroughTheJobResolver(t *testing.T) {
	home := opencodeFixtureHome(t)
	other := "ses_ZYXWVUTSRQponmlkjihgfedcba"
	report := laneinventory.Report{Panes: []laneinventory.Pane{
		{Target: "%1", PanePID: 100, ServerPID: 9, Harness: "opencode", ThreadID: showOpencodeID, HarnessPIDs: []int32{101, 102}},
		{Target: "%2", PanePID: 200, ServerPID: 9, Harness: "opencode", HarnessPIDs: []int32{201}},
		{Target: "%3", PanePID: 300, ServerPID: 9, Harness: "opencode", ThreadID: showOpencodeID, HarnessPIDs: []int32{301, 302},
			PIDThreads: map[int32]string{301: showOpencodeID, 302: other}},
		{Target: "%4", PanePID: 400, ServerPID: 9, Harness: "opencode", ThreadID: "11111111-2222-4333-8444-555555555555", HarnessPIDs: []int32{401}},
		{Target: "%5", PanePID: 500, ServerPID: 9, Harness: "qwen", ThreadID: showOpencodeID, HarnessPIDs: []int32{501}},
	}}
	resolve := newTranscriptResolver(func(context.Context) (laneinventory.Report, error) { return report, nil })
	harness, id, err := resolve(context.Background(), "100", "9", "102")
	if err != nil || harness != "opencode" || id != showOpencodeID {
		t.Fatalf("resolved %s %s %v", harness, id, err)
	}
	reader, closeDB, err := sessiontranscript.OpenReader(home, os.Getuid(), harness, id)
	if err != nil {
		t.Fatal(err)
	}
	defer closeDB()
	page, err := reader.Tail(context.Background())
	if err != nil || len(page.Turns) != 4 || page.AdapterVersion != "opencode/1" {
		t.Fatalf("page %+v %v", page, err)
	}
	// Two processes, two sessions: each gets its own, a third gets none.
	if _, id, err := resolve(context.Background(), "300", "9", "301"); err != nil || id != showOpencodeID {
		t.Fatalf("own session: %s %v", id, err)
	}
	if _, id, err := resolve(context.Background(), "300", "9", "302"); err != nil || id != other {
		t.Fatalf("own session: %s %v", id, err)
	}
	for name, args := range map[string][3]string{
		"no session observed":               {"200", "9", "201"},
		"uuid on an opencode pane":          {"400", "9", "401"},
		"an opencode id on a qwen pane":     {"500", "9", "501"},
		"a process the pane never observed": {"100", "9", "999"},
	} {
		if _, _, err := resolve(context.Background(), args[0], args[1], args[2]); !errors.Is(err, worker.ErrSessionUnbound) {
			t.Fatalf("%s resolved: %v", name, err)
		}
	}
}

func TestTranscriptSummaryReadsAnOpencodeLane(t *testing.T) {
	home := opencodeFixtureHome(t)
	open := func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		return sessiontranscript.OpenReader(home, os.Getuid(), harness, id)
	}
	got, err := transcriptSummary(open, nil)(context.Background(), "opencode", showOpencodeID)
	if err != nil || got.AdapterVersion != "opencode/1" || got.Turns != 4 || !got.TurnsExact || !strings.HasPrefix(got.Digest, "Thanks.") || strings.Contains(got.Digest, "zzzzzzzz") {
		t.Fatalf("summary %+v %v", got, err)
	}
	// With digests not allowed (shell off), only counts and times are returned.
	got, err = transcriptSummary(open, func() bool { return false })(context.Background(), "opencode", showOpencodeID)
	if err != nil || got.Digest != "" || got.Turns != 4 {
		t.Fatalf("summary with digests off: %+v %v", got, err)
	}
}
