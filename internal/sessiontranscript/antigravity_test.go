//go:build linux || darwin

package sessiontranscript

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

const antOtherID = "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff"

type antFix struct {
	t    *testing.T
	home string
	path string
	w    *sql.DB
}

func antSchema(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/antigravity/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func newAntFix(t *testing.T) *antFix {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "state", "antigravity", "conversations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f := &antFix{t: t, home: home, path: filepath.Join(dir, testID+".db")}
	w, err := sql.Open("sqlite", "file:"+f.path+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)&_pragma=wal_autocheckpoint(0)&_pragma=synchronous(off)")
	if err != nil {
		t.Fatal(err)
	}
	w.SetMaxOpenConns(1)
	f.w = w
	t.Cleanup(func() { w.Close() })
	if _, err := w.Exec(antSchema(t)); err != nil {
		t.Fatal(err)
	}
	f.conversation(testID, "1.5.25")
	return f
}

func (f *antFix) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.w.Exec(q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *antFix) conversation(id, version string) {
	f.t.Helper()
	f.exec("INSERT INTO conversation (id, version, title, time_created, time_updated) VALUES (?, ?, 't', 1, 1)", id, version)
}

func (f *antFix) message(id string, created int64, data string) {
	f.t.Helper()
	f.exec("INSERT INTO message (id, conversation_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)", id, testID, created, created, data)
}

func (f *antFix) part(msg, id, data string) {
	f.t.Helper()
	f.exec("INSERT INTO part (id, message_id, conversation_id, time_created, time_updated, data) VALUES (?, ?, ?, 1, 1, ?)", id, msg, testID, data)
}

func (f *antFix) turn(ord int, created int64, role, text string) string {
	f.t.Helper()
	id := fmt.Sprintf("msg_%08d", ord)
	f.message(id, created, ocMsgJSON(role, true))
	f.part(id, fmt.Sprintf("prt_%08d_0", ord), `{"type":"text","text":`+ocQuote(text)+`}`)
	return id
}

func (f *antFix) db() *AntigravityDB {
	f.t.Helper()
	d, err := OpenAntigravity(f.home, os.Getuid(), testID)
	if err != nil {
		f.t.Fatalf("open: %v", err)
	}
	f.t.Cleanup(func() { d.Close() })
	return d
}

func (f *antFix) reader() *Reader {
	f.t.Helper()
	r, err := NewAntigravityReader(testID, f.db())
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func TestAntigravityCursorIsBoundAndTyped(t *testing.T) {
	f := newAntFix(t)
	f.turn(1, 1000, "user", "one")
	f.turn(2, 1001, "user", "two")
	r := f.reader()
	if err := r.SetLimits(1, MaxPageBytes); err != nil {
		t.Fatal(err)
	}
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(page.Older, "a1.") || !strings.HasPrefix(page.Newer, "a1.") {
		t.Fatalf("cursors %q %q", page.Older, page.Newer)
	}
	for _, bad := range []string{
		"a1.", "a1.1000.msg_00000001", "a1.-1.msg_00000001.00000000",
		"a1.01000.msg_00000001.00000000", "a1.1000.msg%2f.00000000", "a1...",
		strings.Replace(page.Older, "a1.", "o1.", 1),
	} {
		if _, err := r.Before(ctxBG, bad); !errors.Is(err, ErrCursor) {
			t.Fatalf("cursor %q: %v", bad, err)
		}
	}
}

func TestAntigravityAdapterRecordsItsSource(t *testing.T) {
	if antigravityAdapter.tag != "antigravity/1" || antigravityAdapter.tested != "1.5.25" {
		t.Fatalf("adapter %+v", antigravityAdapter)
	}
	if !strings.Contains(antigravitySchemaSource, "1.5.25") || !strings.Contains(antigravitySchemaSource, "synthetic") {
		t.Fatal(antigravitySchemaSource)
	}
	if !antigravityAdapter.supported("1.5.25") || !antigravityAdapter.supported("1.0.0") ||
		antigravityAdapter.supported("2.0.0") || antigravityAdapter.supported("") {
		t.Fatal("supported versions changed")
	}
}

func TestAntigravityOpenReaderDispatches(t *testing.T) {
	f := newAntFix(t)
	f.turn(1, 1000, "user", "via opener")
	r, closeFile, err := OpenReader(f.home, os.Getuid(), "antigravity", testID)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFile()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[via opener]" || page.AdapterVersion != "antigravity/1" {
		t.Fatalf("page %+v", page)
	}
	if _, err := NewAntigravityReader(testID, nil); !errors.Is(err, ErrRefused) {
		t.Fatalf("nil database: %v", err)
	}
	if _, err := NewAntigravityReader(ocTestID, &AntigravityDB{}); !errors.Is(err, ErrRefused) {
		t.Fatalf("wrong id shape: %v", err)
	}
	if _, err := OpenSession(t.TempDir(), 1000, "antigravity", testID); !errors.Is(err, ErrHarness) {
		t.Fatalf("file opener for a database harness: %v", err)
	}
}

func TestAntigravityTailReadsConversation(t *testing.T) {
	f := newAntFix(t)
	for i := 1; i <= 5; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		f.turn(i, int64(1000+i), role, fmt.Sprintf("turn %d", i))
	}
	page, err := f.reader().Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[turn 1 turn 2 turn 3 turn 4 turn 5]" {
		t.Fatalf("turns %s", got)
	}
	if !page.StartReached || page.Degraded || page.AdapterVersion != "antigravity/1" || page.Harness != "antigravity" || page.SessionID != testID {
		t.Fatalf("page %+v", page)
	}
	if page.Turns[0].Role != "user" || page.Turns[1].Role != "assistant" || page.Turns[0].Time == "" {
		t.Fatalf("turn shape %+v", page.Turns[:2])
	}
}

func TestAntigravityPagesByRowCursorAcrossTies(t *testing.T) {
	f := newAntFix(t)
	const n = 17
	for i := 1; i <= n; i++ {
		f.turn(i, 5000, "user", fmt.Sprintf("t%d", i))
	}
	r := f.reader()
	if err := r.SetLimits(4, MaxPageBytes); err != nil {
		t.Fatal(err)
	}
	var pages []Page
	cur := ""
	for calls := 0; ; calls++ {
		if calls > 10 {
			t.Fatal("paging did not end")
		}
		p, err := r.Before(ctxBG, cur)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, p)
		if p.Older == "" {
			if !p.StartReached {
				t.Fatal("empty older cursor without StartReached")
			}
			break
		}
		cur = p.Older
	}
	var got []string
	for i := len(pages) - 1; i >= 0; i-- {
		for _, turn := range pages[i].Turns {
			got = append(got, turn.HarnessMessageID)
		}
	}
	if len(got) != n {
		t.Fatalf("read %d turns, want %d: %v", len(got), n, got)
	}
	for i, id := range got {
		want := fmt.Sprintf("msg_%08d", i+1)
		if id != want {
			t.Fatalf("turn %d is %s, want %s", i, id, want)
		}
	}
}

func TestAntigravityAfterFollowsNewTurnsAndHoldsUnfinished(t *testing.T) {
	f := newAntFix(t)
	f.turn(1, 1000, "user", "old")
	page, err := f.reader().Tail(ctxBG)
	if err != nil || len(page.Turns) != 1 {
		t.Fatalf("tail: %v %+v", err, page)
	}
	// The newest assistant message has no completion time: it is still being
	// written, so neither page nor cursor covers it.
	f.message("msg_00000002", 1001, ocMsgJSON("assistant", false))
	f.part("msg_00000002", "prt_00000002_0", `{"type":"text","text":"unfinished"}`)
	r := f.reader()
	next, err := r.After(ctxBG, page.Newer)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Turns) != 0 || next.Newer != page.Newer || next.More {
		t.Fatalf("unfinished turn returned: %+v", next)
	}
	// Finish it: the same cursor now returns it once.
	f.exec("UPDATE message SET data = ? WHERE id = 'msg_00000002'", ocMsgJSON("assistant", true))
	next, err = r.After(ctxBG, page.Newer)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(next)); got != "[unfinished]" {
		t.Fatalf("after: %s", got)
	}
	// A newest message without a part is held too; adding the part returns it.
	f.message("msg_00000003", 1002, ocMsgJSON("user", true))
	held, err := r.After(ctxBG, next.Newer)
	if err != nil {
		t.Fatal(err)
	}
	if len(held.Turns) != 0 || held.Newer != next.Newer {
		t.Fatalf("part-less turn returned: %+v", held)
	}
	f.part("msg_00000003", "prt_00000003_0", `{"type":"text","text":"newest"}`)
	last, err := r.After(ctxBG, next.Newer)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(last)); got != "[newest]" {
		t.Fatalf("newest: %s", got)
	}
}

func TestAntigravityDegradesUnknownVersionAndShape(t *testing.T) {
	f := newAntFix(t)
	f.turn(1, 1000, "user", "hello")
	f.exec("UPDATE conversation SET version = '2.0.0'")
	page, err := f.reader().Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if !page.Degraded || page.DegradedReason != ReasonVersion || len(page.Turns) != 1 {
		t.Fatalf("version page %+v", page)
	}

	// A database without the indexes is not read: a bounded query would scan.
	home := t.TempDir()
	dir := filepath.Join(home, ".local", "state", "antigravity", "conversations")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := sql.Open("sqlite", "file:"+filepath.Join(dir, testID+".db"))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Exec(`CREATE TABLE conversation (id text PRIMARY KEY, version text NOT NULL);
		CREATE TABLE message (id text PRIMARY KEY, conversation_id text NOT NULL, time_created integer NOT NULL, data text NOT NULL);
		CREATE TABLE part (id text PRIMARY KEY, message_id text NOT NULL, data text NOT NULL);
		INSERT INTO conversation VALUES ('` + testID + `', '1.5.25');`); err != nil {
		t.Fatal(err)
	}
	d, err := OpenAntigravity(home, os.Getuid(), testID)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r, err := NewAntigravityReader(testID, d)
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Degraded || p.DegradedReason != ReasonShape || !p.StartReached {
		t.Fatalf("shape page %+v", p)
	}
}

func TestAntigravityNeverOpensCredentialsOrOtherConversations(t *testing.T) {
	f := newAntFix(t)
	f.turn(1, 1000, "user", "safe conversation")
	state := filepath.Join(f.home, ".local", "state", "antigravity")
	token := "sk-ant-api03-PLANTEDTOKEN0123456789"
	for name, body := range map[string]string{
		"oauth_token.json":    `{"access_token":"` + token + `"}`,
		"history.jsonl":       `{"secret":"` + token + `"}`,
		"credentials.json":    token,
		"conversations/other": token,
	} {
		if err := os.WriteFile(filepath.Join(state, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(state, "conversations", antOtherID+".db"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	// A link in place of the bound database is refused, not followed.
	if err := os.WriteFile(filepath.Join(state, "token-target"), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(state, "conversations", "cccccccc-dddd-4eee-8fff-000000000000.db")
	if err := os.Symlink(filepath.Join(state, "token-target"), link); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var paths []string
	old := antigravitySQLOpen
	antigravitySQLOpen = func(driver, dsn string) (*sql.DB, error) {
		mu.Lock()
		paths = append(paths, dsn)
		mu.Unlock()
		return old(driver, dsn)
	}
	t.Cleanup(func() { antigravitySQLOpen = old })

	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[safe conversation]" {
		t.Fatalf("turns %s", got)
	}
	idx, err := r.Summary(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprint(page, idx)
	if strings.Contains(raw, "PLANTEDTOKEN") {
		t.Fatal("a credential reached the transcript")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(paths) != 1 || !strings.Contains(paths[0], testID+".db") {
		t.Fatalf("opened paths %v", paths)
	}
	for _, p := range paths {
		if strings.Contains(p, "oauth") || strings.Contains(p, "history") || strings.Contains(p, "credentials") || strings.Contains(p, antOtherID) {
			t.Fatalf("credential or other conversation opened: %s", p)
		}
	}
	if _, err := OpenAntigravity(f.home, os.Getuid(), "cccccccc-dddd-4eee-8fff-000000000000"); !errors.Is(err, ErrRefused) {
		t.Fatalf("symlinked conversation database: %v", err)
	}
}

func TestAntigravityAllowlistAcceptsOnlyOneConversationDB(t *testing.T) {
	db := ".local/state/antigravity/conversations/" + testID + ".db"
	if !allowedRel("antigravity", testID, db) {
		t.Fatal("the conversation path was refused")
	}
	for _, rel := range []string{
		".local/state/antigravity/oauth_token.json",
		".local/state/antigravity/credentials.json",
		".local/state/antigravity/history.jsonl",
		".local/state/antigravity/history.db",
		".local/state/antigravity/conversations/" + testID + ".db-wal",
		".local/state/antigravity/conversations/" + testID + ".db-shm",
		".local/state/antigravity/conversations/" + testID + ".db-journal",
		".local/state/antigravity/conversations/" + testID + ".db.bak",
		".local/state/antigravity/conversations/" + antOtherID + ".db",
		".local/state/antigravity/conversations/artifacts/" + testID + ".db",
		".config/antigravity/conversations/" + testID + ".db",
		".antigravity/conversations/" + testID + ".db",
		"./" + db, db + "/", "", "/" + db, ".local\\state\\antigravity\\conversations\\" + testID + ".db",
	} {
		if allowedRel("antigravity", testID, rel) {
			t.Fatalf("%q was allowed", rel)
		}
	}
	for _, harness := range []string{"claude", "codex", "qwen", "opencode", "", "Antigravity"} {
		if allowedRel(harness, testID, db) {
			t.Fatalf("harness %q reached the conversation database", harness)
		}
	}
}

func TestAntigravityReaderIsReadOnly(t *testing.T) {
	f := newAntFix(t)
	f.turn(1, 1000, "user", "hello")
	d := f.db()
	for _, q := range []string{
		`INSERT INTO conversation (id, version, time_created, time_updated) VALUES ('` + antOtherID + `', '1.5.25', 1, 1)`,
		`UPDATE conversation SET version = '2.0.0'`,
		`DELETE FROM message`,
		`CREATE TABLE planted (x text)`,
	} {
		if _, err := d.db.Exec(q); err == nil {
			t.Fatalf("read-only database accepted %q", q)
		}
	}
	var mode string
	if err := d.db.QueryRow(`PRAGMA query_only`).Scan(&mode); err != nil || mode != "1" {
		t.Fatalf("query_only=%q err=%v", mode, err)
	}
}

func TestAntigravityRedactsPlantedSecrets(t *testing.T) {
	secrets := []string{
		"ghp_" + strings.Repeat("aB3dE5gH7", 4),
		"Authorization: Bearer zzzzzzzzzzzzzzzzzzzzzzzzzz",
		`{"password": "planted-hunter2-value"}`,
		"-----BEGIN RSA PRIVATE KEY-----\nplanted-pem-body\n-----END RSA PRIVATE KEY-----",
	}
	f := newAntFix(t)
	ord := 0
	for _, s := range secrets {
		ord++
		f.turn(ord, int64(1000+ord), "assistant", "before "+s+" after")
		ord++
		f.turn(ord, int64(1000+ord), "user", "user typed "+s)
	}
	ord++
	id := fmt.Sprintf("msg_%08d", ord)
	f.message(id, int64(1000+ord), ocMsgJSON("assistant", true))
	f.part(id, id+"_0", ocJSON(t, map[string]any{"type": "tool", "callID": "c", "tool": "bash", "state": map[string]any{
		"status": "completed", "input": map[string]any{"command": "curl -H '" + secrets[1] + "'", "password": "planted-pw-789"},
		"output": "out " + secrets[0], "time": map[string]any{"start": 1, "end": 2}}}))
	r := f.reader()
	var all []Page
	cur := ""
	for {
		p, err := r.Before(ctxBG, cur)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, p)
		if p.Older == "" {
			break
		}
		cur = p.Older
	}
	idx, err := r.Summary(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprint(all, idx)
	for _, frag := range []string{"aB3dE5gH7", "zzzzzzzzzzzz", "planted-hunter2", "planted-pem-body", "planted-pw-789"} {
		if strings.Contains(raw, frag) {
			t.Fatalf("secret fragment %q leaked", frag)
		}
	}
	if !strings.Contains(raw, "[redacted]") {
		t.Fatal("nothing was marked redacted")
	}
}
