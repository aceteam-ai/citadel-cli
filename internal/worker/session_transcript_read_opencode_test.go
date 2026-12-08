//go:build linux || darwin

package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/aceteam-ai/citadel-cli/internal/sessiontranscript"
)

const ocTranscriptSession = "ses_0123456789abcdefABCDEFGHIJ"

// ocHome builds a synthetic opencode database (the DDL the reader's own
// fixtures use) with n finished text messages.
func ocHome(t *testing.T, n int) (home string, w *sql.DB) {
	t.Helper()
	home = t.TempDir()
	dir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile("../sessiontranscript/testdata/opencode/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	w, err = sql.Open("sqlite", "file:"+filepath.Join(dir, "opencode.db")+"?_pragma=journal_mode(wal)&_pragma=synchronous(off)")
	if err != nil {
		t.Fatal(err)
	}
	w.SetMaxOpenConns(1)
	t.Cleanup(func() { w.Close() })
	if _, err := w.Exec(string(ddl)); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Exec("INSERT INTO session (id, project_id, slug, directory, title, version, time_created, time_updated) VALUES (?, 'p', 's', '/w', 't', '1.19.6', 1, 1)", ocTranscriptSession); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= n; i++ {
		ocAdd(t, w, i, fmt.Sprintf("oc turn %d", i))
	}
	return home, w
}

func ocAdd(t *testing.T, w *sql.DB, i int, text string) {
	t.Helper()
	id := fmt.Sprintf("msg_%08d", i)
	if _, err := w.Exec("INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, 1, ?)",
		id, ocTranscriptSession, 1000+i, `{"role":"user","time":{"created":1}}`); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"type": "text", "text": text})
	if _, err := w.Exec("INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, 1, 1, ?)",
		fmt.Sprintf("prt_%08d", i), id, ocTranscriptSession, string(raw)); err != nil {
		t.Fatal(err)
	}
}

func ocConfig(env *transcriptEnv, home string) SessionTranscriptConfig {
	cfg := env.handler().cfg
	cfg.Resolve = func(_ context.Context, panePID, serverPID, _ string) (string, string, error) {
		if panePID != "1234" || serverPID != "800" {
			return "", "", ErrSessionUnbound
		}
		return "opencode", ocTranscriptSession, nil
	}
	cfg.Open = func(harness, id string) (*sessiontranscript.Reader, func() error, error) {
		env.opened = append(env.opened, harness+":"+id)
		db, err := sessiontranscript.OpenOpencode(home, os.Getuid(), id)
		if err != nil {
			return nil, nil, err
		}
		r, err := sessiontranscript.NewDBReader(id, db)
		if err != nil {
			_ = db.Close()
			return nil, nil, err
		}
		return r, db.Close, nil
	}
	return cfg
}

// A bound opencode lane is served through the same job: row cursors pass the
// cursor check and the result has the same envelope.
func TestSessionTranscriptReadServesAnOpencodeLane(t *testing.T) {
	home, w := ocHome(t, 70)
	env := newTranscriptEnv(nil)
	h := NewSessionTranscriptReadHandler(ocConfig(env, home))
	out, reason := execTranscript(t, h, transcriptJob(nil))
	if reason != "" {
		t.Fatal(reason)
	}
	if out["harness"] != "opencode" || out["adapter_version"] != "opencode/1" || out["degraded"] != false || out["start_reached"] != false {
		t.Fatalf("envelope %v", out)
	}
	texts := turnTexts(out)
	if len(texts) != 50 || texts[49] != "oc turn 70" || texts[0] != "oc turn 21" {
		t.Fatalf("turns %d: %v", len(texts), texts)
	}
	if index, ok := out["index"].(map[string]any); !ok || index["adapter_version"] != "opencode/1" || index["harness"] != "opencode" || fmt.Sprint(index["turns"]) != "70" {
		t.Fatalf("index %v", out["index"])
	}
	if len(env.opened) == 0 || env.opened[0] != "opencode:"+ocTranscriptSession {
		t.Fatalf("opened %v", env.opened)
	}
	older, _ := out["next_cursor"].(string)
	newer, _ := out["newer_cursor"].(string)
	if !strings.HasPrefix(older, "o1.") || !strings.HasPrefix(newer, "o1.") {
		t.Fatalf("cursors %q %q", older, newer)
	}
	// Page back, then follow forward.
	out, reason = execTranscript(t, h, transcriptJob(map[string]any{"cursor": older}))
	if reason != "" || len(turnTexts(out)) != 20 || out["start_reached"] != true || turnTexts(out)[0] != "oc turn 1" {
		t.Fatalf("older: %q %v", reason, turnTexts(out))
	}
	ocAdd(t, w, 71, "oc later")
	out, reason = execTranscript(t, h, transcriptJob(map[string]any{"direction": "newer", "cursor": newer}))
	if reason != "" || strings.Join(turnTexts(out), "|") != "oc later" {
		t.Fatalf("newer: %q %v", reason, turnTexts(out))
	}
	// A cursor that does not parse, or is for another session, is refused as such.
	for _, bad := range []string{"o1.5.msg_1.deadbeef", "o1.5..deadbeef", "o1.x.msg_1.deadbeef", "o1.5.msg 1.deadbeef", "o2.5.msg_1.deadbeef"} {
		if _, reason := execTranscript(t, h, transcriptJob(map[string]any{"cursor": bad})); reason != "cursor_invalid" {
			t.Fatalf("%q: reason %q", bad, reason)
		}
	}
}

func TestSessionTranscriptReadOpencodeRefusals(t *testing.T) {
	home, _ := ocHome(t, 2)
	env := newTranscriptEnv(nil)
	cfg := ocConfig(env, home)
	// An unbound pane, and a database that is missing, are typed refusals.
	cfg.Resolve = func(context.Context, string, string, string) (string, string, error) {
		return "", "", ErrSessionUnbound
	}
	if _, reason := execTranscript(t, NewSessionTranscriptReadHandler(cfg), transcriptJob(nil)); reason != "session_not_bound" {
		t.Fatalf("unbound: %q", reason)
	}
	if _, reason := execTranscript(t, NewSessionTranscriptReadHandler(ocConfig(newTranscriptEnv(nil), t.TempDir())), transcriptJob(nil)); reason != "transcript_unavailable" {
		t.Fatalf("no database: %q", reason)
	}
}

func TestSessionTranscriptReadOpencodeDegradesOnAnUnknownSchema(t *testing.T) {
	home, w := ocHome(t, 2)
	if _, err := w.Exec("DROP INDEX message_session_time_created_id_idx"); err != nil {
		t.Fatal(err)
	}
	env := newTranscriptEnv(nil)
	out, reason := execTranscript(t, NewSessionTranscriptReadHandler(ocConfig(env, home)), transcriptJob(nil))
	if reason != "" || out["degraded"] != true || out["degraded_reason"] != sessiontranscript.ReasonShape || len(turnTexts(out)) != 0 {
		t.Fatalf("reason %q result %v", reason, out)
	}
}
