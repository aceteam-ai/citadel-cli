//go:build linux || darwin

package sessiontranscript

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

const ocSession = "ses_0123456789abcdefABCDEFGHIJ"
const ocOtherSession = "ses_ZYXWVUTSRQponmlkjihgfedcba"

// ocFix is a synthetic opencode database in a temporary home. The writer
// connection stays open, as opencode's own does, so the WAL is live.
type ocFix struct {
	t    *testing.T
	home string
	path string
	w    *sql.DB
	mu   sync.Mutex
	n    int
}

func ocSchema(t *testing.T) string { return ocSchemaFile(t, "schema.sql") }

func ocSchemaFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/opencode/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func newOcFix(t *testing.T) *ocFix {
	t.Helper()
	f := newOcFixWith(t, "schema.sql")
	f.session(ocSession, "1.19.6")
	return f
}

// newOcFixWith builds a database from the named schema files.
func newOcFixWith(t *testing.T, schemas ...string) *ocFix {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &ocFix{t: t, home: home, path: filepath.Join(dir, "opencode.db")}
	w, err := sql.Open("sqlite", "file:"+f.path+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)&_pragma=wal_autocheckpoint(0)&_pragma=synchronous(off)")
	if err != nil {
		t.Fatal(err)
	}
	w.SetMaxOpenConns(1)
	f.w = w
	t.Cleanup(func() { w.Close() })
	for _, name := range schemas {
		if _, err := w.Exec(ocSchemaFile(t, name)); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *ocFix) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.w.Exec(q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *ocFix) session(id, version string) {
	f.t.Helper()
	f.exec("INSERT INTO session (id, project_id, slug, directory, title, version, time_created, time_updated) VALUES (?, 'prj', 's', '/work', 't', ?, 1, 1)", id, version)
}

// message inserts a message row; data is the JSON as the projector stores it.
func (f *ocFix) message(id string, created int64, data string) {
	f.t.Helper()
	f.exec("INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)", id, ocSession, created, created, data)
}

func (f *ocFix) part(msg, id, data string) {
	f.t.Helper()
	f.exec("INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, 1, 1, ?)", id, msg, ocSession, data)
}

func ocMsgJSON(role string, completed bool) string {
	if role == "assistant" && completed {
		return `{"role":"assistant","time":{"created":1,"completed":2},"agent":"build","modelID":"m","providerID":"p"}`
	}
	if role == "assistant" {
		return `{"role":"assistant","time":{"created":1},"agent":"build","modelID":"m","providerID":"p"}`
	}
	return `{"role":"user","time":{"created":1},"agent":"build","model":{"providerID":"p","modelID":"m"}}`
}

func ocQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}

// turn inserts a finished message with one text part. The ordinal drives both
// the id and, unless created is given, the time.
func (f *ocFix) turn(ord int, created int64, role, text string) string {
	f.t.Helper()
	id := fmt.Sprintf("msg_%08d", ord)
	f.message(id, created, ocMsgJSON(role, true))
	f.part(id, fmt.Sprintf("prt_%08d_0", ord), `{"type":"text","text":`+ocQuote(text)+`}`)
	return id
}

func (f *ocFix) db() *OpencodeDB {
	f.t.Helper()
	d, err := OpenOpencode(f.home, os.Getuid(), ocSession)
	if err != nil {
		f.t.Fatalf("open: %v", err)
	}
	f.t.Cleanup(func() { d.Close() })
	return d
}

func (f *ocFix) reader() *Reader {
	f.t.Helper()
	r, err := NewDBReader(ocSession, f.db())
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func texts(p Page) []string {
	var out []string
	for _, t := range p.Turns {
		out = append(out, t.Text)
	}
	return out
}

var ctxBG = context.Background()

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("condition not reached")
}
