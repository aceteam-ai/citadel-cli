//go:build linux || darwin

package sessiontranscript

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ordOf extracts the ordinal from a fixture message id.
func ordOf(t *testing.T, id string) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimPrefix(id, "msg_"))
	if err != nil {
		t.Fatalf("message id %q", id)
	}
	return n
}

func ids(p Page) []string {
	var out []string
	for _, t := range p.Turns {
		out = append(out, t.HarnessMessageID)
	}
	return out
}

func TestOpencodeTailReadsNewestTurns(t *testing.T) {
	f := newOcFix(t)
	for i := 1; i <= 5; i++ {
		role := "user"
		if i%2 == 0 {
			role = "assistant"
		}
		f.turn(i, int64(1000+i), role, fmt.Sprintf("turn %d", i))
	}
	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[turn 1 turn 2 turn 3 turn 4 turn 5]" {
		t.Fatalf("turns %s", got)
	}
	if !page.StartReached || page.Degraded || page.AdapterVersion != "opencode/1" || page.Harness != "opencode" || page.Older != "" {
		t.Fatalf("page %+v", page)
	}
	if page.Turns[0].Role != "user" || page.Turns[1].Role != "assistant" || page.Turns[0].Time == "" {
		t.Fatalf("turn shape %+v", page.Turns[:2])
	}
}

// insertLoop inserts finished messages until stop is closed. Each insert is
// newer than every earlier one, as opencode's are. It reports the first error.
func insertLoop(f *ocFix, from int, stop <-chan struct{}, count *atomic.Int64) error {
	for ord := from; ; ord++ {
		select {
		case <-stop:
			return nil
		default:
		}
		id := fmt.Sprintf("msg_%08d", ord)
		tx, err := f.w.Begin()
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, ?, ?)",
			id, ocSession, int64(5_000_000+ord/3), 1, ocMsgJSON("user", true)); err == nil {
			_, err = tx.Exec("INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) VALUES (?, ?, ?, 1, 1, ?)",
				fmt.Sprintf("prt_%08d_0", ord), id, ocSession, `{"type":"text","text":"new"}`)
		}
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		count.Add(1)
		time.Sleep(time.Millisecond)
	}
}

func TestOpencodePagesBackwardsWithoutDuplicatesWhileWriterInserts(t *testing.T) {
	f := newOcFix(t)
	// Rows share creation times in threes, so every page boundary can land
	// inside a tie.
	const initial = 230
	for i := 1; i <= initial; i++ {
		f.turn(i, int64(1000+i/3), "user", fmt.Sprintf("m%d", i))
	}
	r := f.reader()

	stop := make(chan struct{})
	var inserted atomic.Int64
	var wg sync.WaitGroup
	var werr error
	wg.Add(1)
	go func() { defer wg.Done(); werr = insertLoop(f, 1000, stop, &inserted) }()
	waitFor(t, 5*time.Second, func() bool { return inserted.Load() >= 5 })

	first, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Turns) != 50 || first.Older == "" || first.StartReached {
		t.Fatalf("first page: %d turns, older=%q start=%v", len(first.Turns), first.Older, first.StartReached)
	}
	pages := []Page{first}
	for cur := first.Older; cur != ""; {
		// More rows must arrive between every two pages.
		mark := inserted.Load()
		waitFor(t, 5*time.Second, func() bool { return inserted.Load() >= mark+2 })
		p, err := r.Before(ctxBG, cur)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, p)
		cur = p.Older
		if len(pages) > 20 {
			t.Fatal("paging did not end")
		}
	}
	close(stop)
	wg.Wait()
	if werr != nil {
		t.Fatalf("writer: %v", werr)
	}
	if !pages[len(pages)-1].StartReached {
		t.Fatal("never reached the start")
	}

	// Oldest page first: the concatenation is one strictly increasing run.
	var all []string
	for i := len(pages) - 1; i >= 0; i-- {
		all = append(all, ids(pages[i])...)
	}
	seen := map[string]bool{}
	prev := 0
	for _, id := range all {
		if seen[id] {
			t.Fatalf("%s returned twice", id)
		}
		seen[id] = true
		n := ordOf(t, id)
		if prev != 0 {
			want := prev + 1
			if prev == initial {
				want = 1000
			}
			if n != want {
				t.Fatalf("after %d came %d, want %d (skip or reorder)", prev, n, want)
			}
		}
		prev = n
	}
	if ordOf(t, all[0]) != 1 {
		t.Fatalf("run starts at %s", all[0])
	}

	// The forward cursor from the newest page picks up what was inserted
	// since, once and in order, with nothing missing.
	step := func(n int) int {
		if n == initial {
			return 1000
		}
		return n + 1
	}
	last := ordOf(t, ids(first)[len(first.Turns)-1])
	for cur := first.Newer; ; {
		p, err := r.After(ctxBG, cur)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids(p) {
			n := ordOf(t, id)
			if n != step(last) {
				t.Fatalf("forward: after %d came %d", last, n)
			}
			last = n
		}
		cur = p.Newer
		if !p.More {
			break
		}
	}
	if want := 999 + int(inserted.Load()); last != want {
		t.Fatalf("forward run ended at %d, want %d", last, want)
	}
}

func TestOpencodeTieBreakAcrossPageBoundary(t *testing.T) {
	f := newOcFix(t)
	// Every row has the same creation time: only the id orders them.
	const n = 17
	for i := 1; i <= n; i++ {
		f.turn(i, 5000, "user", fmt.Sprintf("t%d", i))
	}
	r := f.reader()
	if err := r.SetLimits(4, MaxPageBytes); err != nil {
		t.Fatal(err)
	}
	var got []int
	cur := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatal("no end")
		}
		p, err := r.Before(ctxBG, cur)
		if err != nil {
			t.Fatal(err)
		}
		var run []int
		for _, id := range ids(p) {
			run = append(run, ordOf(t, id))
		}
		got = append(run, got...)
		if p.Older == "" {
			break
		}
		cur = p.Older
	}
	if len(got) != n {
		t.Fatalf("got %d turns: %v", len(got), got)
	}
	for i, v := range got {
		if v != i+1 {
			t.Fatalf("tie order broken: %v", got)
		}
	}
	// Forward over the same ties, from the very start.
	start := encodeRowCursor("opencode", ocSession, ocPos{})
	var fwd []int
	for cur := start; ; {
		p, err := r.After(ctxBG, cur)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids(p) {
			fwd = append(fwd, ordOf(t, id))
		}
		cur = p.Newer
		if !p.More {
			break
		}
	}
	if fmt.Sprint(fwd) != fmt.Sprint(got) {
		t.Fatalf("forward %v, backward %v", fwd, got)
	}
}

func TestOpencodeReaderCannotWrite(t *testing.T) {
	f := newOcFix(t)
	f.turn(1, 1000, "user", "hello")
	d := f.db()
	var queryOnly int
	if err := d.db.QueryRowContext(ctxBG, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 1 {
		t.Fatalf("query_only = %d (%v), want 1", queryOnly, err)
	}
	_, err := d.db.ExecContext(ctxBG, "INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES ('msg_x', ?, 1, 1, '{}')", ocSession)
	if err == nil {
		t.Fatal("write through the reader's handle succeeded")
	}
	// query_only is only one of two independent pins: with it switched off the
	// read-only open flag must still refuse the write.
	if _, err := d.db.ExecContext(ctxBG, "PRAGMA query_only = 0"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES ('msg_y', 'x', 1, 1, '{}')",
		"DELETE FROM message",
		"CREATE TABLE intruder (x)",
		"PRAGMA journal_mode = DELETE",
	} {
		if _, err := d.db.ExecContext(ctxBG, q); err == nil {
			// journal_mode returns a row rather than failing; it must not change.
			if !strings.HasPrefix(q, "PRAGMA") {
				t.Fatalf("%q succeeded with query_only off", q)
			}
		}
	}
	var n int
	if err := f.w.QueryRow("SELECT count(*) FROM message").Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows after write attempts: %d %v", n, err)
	}
	var mode string
	if err := f.w.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal mode %q %v", mode, err)
	}
	var tables int
	if err := f.w.QueryRow("SELECT count(*) FROM sqlite_master WHERE name = 'intruder'").Scan(&tables); err != nil || tables != 0 {
		t.Fatal("a table was created")
	}
}

// snapshotDir copies a live database, WAL included, into a fresh directory, as
// a crashed or paused opencode would have left it: frames that were never
// checkpointed and no process with the file open.
func snapshotDir(t *testing.T, f *ocFix) (home, dbPath string) {
	t.Helper()
	home = t.TempDir()
	dir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(f.path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "opencode.db"+suffix), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home, filepath.Join(dir, "opencode.db")
}

func dirState(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = raw
	}
	return out
}

func TestOpencodeReadLeavesTheDatabaseByteIdentical(t *testing.T) {
	f := newOcFix(t)
	for i := 1; i <= 30; i++ {
		f.turn(i, int64(1000+i), "user", fmt.Sprintf("m%d", i))
	}
	home, dbPath := snapshotDir(t, f)
	dir := filepath.Dir(dbPath)
	before := dirState(t, dir)
	if len(before["opencode.db-wal"]) == 0 {
		t.Fatal("fixture has no uncheckpointed WAL frames")
	}
	// The rows are only in the WAL: the main file alone does not hold them.
	d, err := OpenOpencode(home, os.Getuid(), ocSession)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewDBReader(ocSession, d)
	if err != nil {
		t.Fatal(err)
	}
	page, err := r.Tail(ctxBG)
	if err != nil || len(page.Turns) != 30 {
		t.Fatalf("read %d turns: %v", len(page.Turns), err)
	}
	if _, err := r.Summary(ctxBG); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	after := dirState(t, dir)
	for name, was := range before {
		if !bytes.Equal(was, after[name]) {
			t.Fatalf("%s changed by a read", name)
		}
	}
	// The only addition a read may make is the shared-memory index, which
	// SQLite rebuilds from the WAL and which holds no data of its own.
	for name := range after {
		if _, ok := before[name]; !ok && name != "opencode.db-shm" {
			t.Fatalf("a read created %s", name)
		}
	}
}

func TestOpencodeUnknownSchemaIsDegraded(t *testing.T) {
	mutate := map[string]struct {
		sql    string
		reason string
	}{
		"message table missing":  {"DROP TABLE part; DROP TABLE message;", ReasonShape},
		"a column was renamed":   {"ALTER TABLE message RENAME COLUMN data TO payload;", ReasonShape},
		"cursor index missing":   {"DROP INDEX message_session_time_created_id_idx;", ReasonShape},
		"part index missing":     {"DROP INDEX part_message_id_id_idx;", ReasonShape},
		"later layout":           {"DROP TABLE part; DROP TABLE message; CREATE TABLE session_v2 (id text PRIMARY KEY); CREATE TABLE session_message (id text);", ReasonVersion},
		"index with other order": {"DROP INDEX message_session_time_created_id_idx; CREATE INDEX message_other ON message (session_id, id, time_created);", ReasonShape},
	}
	for name, tc := range mutate {
		t.Run(name, func(t *testing.T) {
			f := newOcFix(t)
			f.turn(1, 1000, "user", "kept")
			f.exec("PRAGMA foreign_keys = OFF")
			f.exec(tc.sql)
			d, err := OpenOpencode(f.home, os.Getuid(), ocSession)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer d.Close()
			r, err := NewDBReader(ocSession, d)
			if err != nil {
				t.Fatal(err)
			}
			for _, call := range []func() (Page, error){
				func() (Page, error) { return r.Tail(ctxBG) },
				func() (Page, error) { return r.Before(ctxBG, "") },
				func() (Page, error) { return r.After(ctxBG, encodeRowCursor("opencode", ocSession, ocPos{})) },
			} {
				page, err := call()
				if err != nil {
					t.Fatal(err)
				}
				if !page.Degraded || page.DegradedReason != tc.reason || len(page.Turns) != 0 {
					t.Fatalf("page %+v", page)
				}
			}
			idx, err := r.Summary(ctxBG)
			if err != nil || !idx.Degraded || idx.DegradedWhy != tc.reason {
				t.Fatalf("summary %+v %v", idx, err)
			}
		})
	}
}

func TestOpencodeNotADatabaseOrEmptyFile(t *testing.T) {
	f := newOcFix(t)
	f.w.Close()
	for name, body := range map[string][]byte{
		"garbage":       bytes.Repeat([]byte("not a database "), 100),
		"empty":         {},
		"truncated hdr": []byte("SQLite format 3\x00"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(f.path, body, 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(f.path + "-wal")
			_ = os.Remove(f.path + "-shm")
			d, err := OpenOpencode(f.home, os.Getuid(), ocSession)
			if err == nil {
				// An empty file is a valid empty database: no schema, so degraded.
				defer d.Close()
				r, _ := NewDBReader(ocSession, d)
				p, e := r.Tail(ctxBG)
				if e != nil || !p.Degraded {
					t.Fatalf("page %+v %v", p, e)
				}
				return
			}
			if !errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrNotFound) {
				t.Fatalf("err %v", err)
			}
		})
	}
}

func TestOpencodeMissingSession(t *testing.T) {
	f := newOcFix(t)
	if _, err := OpenOpencode(f.home, os.Getuid(), ocOtherSession); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session: %v", err)
	}
	for _, bad := range []string{"", "ses_", "ses_short", "SES_" + ocSession[4:], "msg_" + ocSession[4:], ocSession + "/../x", ocSession + " "} {
		if _, err := OpenOpencode(f.home, os.Getuid(), bad); !errors.Is(err, ErrRefused) {
			t.Fatalf("id %q: %v", bad, err)
		}
	}
}

func TestOpencodeSessionVersionDegradesButReads(t *testing.T) {
	for version, degraded := range map[string]bool{"1.19.6": false, "1.2.0": false, "2.4.5": true, "": true, "local": true} {
		f := newOcFix(t)
		f.exec("UPDATE session SET version = ?", version)
		f.turn(1, 1000, "user", "still read")
		r := f.reader()
		page, err := r.Tail(ctxBG)
		if err != nil || len(page.Turns) != 1 {
			t.Fatalf("version %q: %v %+v", version, err, page)
		}
		if page.Degraded != degraded || (degraded && page.DegradedReason != ReasonVersion) {
			t.Fatalf("version %q: %+v", version, page)
		}
		if strings.Contains(fmt.Sprint(page), version) && version != "" {
			t.Fatalf("version text echoed: %+v", page)
		}
	}
}

func TestOpencodeMalformedRowsAreSkippedNotFatal(t *testing.T) {
	f := newOcFix(t)
	f.turn(1, 1000, "user", "before")
	f.message("msg_00000002", 1001, `{not json`)
	f.part("msg_00000002", "prt_00000002_0", `{"type":"text","text":"x"}`)
	f.message("msg_00000003", 1002, `{"role":"system"}`)
	f.part("msg_00000003", "prt_00000003_0", `{"type":"text","text":"x"}`)
	f.turn(4, 1003, "assistant", "after")
	// A part that is not JSON, and one that is not an object.
	f.message("msg_00000005", 1004, ocMsgJSON("user", true))
	f.part("msg_00000005", "prt_00000005_0", `[1,2`)
	f.turn(6, 1005, "user", "last")
	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[before after last]" {
		t.Fatalf("turns %s", got)
	}
	if !page.Degraded || page.DegradedReason != ReasonShape || page.Skipped != 3 {
		t.Fatalf("page %+v", page)
	}
}

func TestOpencodeOversizeRowsAreCountedNotLoaded(t *testing.T) {
	f := newOcFix(t)
	f.turn(1, 1000, "user", "small")
	// A message row and a part over their caps.
	f.message("msg_00000002", 1001, `{"role":"user","pad":"`+strings.Repeat("x", maxOpencodeMessageBytes)+`"}`)
	f.part("msg_00000002", "prt_00000002_0", `{"type":"text","text":"never seen"}`)
	f.message("msg_00000003", 1002, ocMsgJSON("assistant", true))
	f.part("msg_00000003", "prt_00000003_0", `{"type":"text","text":"`+strings.Repeat("y", maxOpencodePartBytes)+`"}`)
	f.part("msg_00000003", "prt_00000003_1", `{"type":"text","text":"small part"}`)
	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[small small part]" {
		t.Fatalf("turns %q", got)
	}
	if page.Skipped != 2 {
		t.Fatalf("skipped %d", page.Skipped)
	}
	for _, t1 := range page.Turns {
		if strings.Contains(t1.Text, "never seen") {
			t.Fatal("oversize row content returned")
		}
	}
}

func TestOpencodePartCountIsBounded(t *testing.T) {
	f := newOcFix(t)
	f.message("msg_00000001", 1000, ocMsgJSON("assistant", true))
	for i := 0; i < maxOpencodeParts+40; i++ {
		f.part("msg_00000001", fmt.Sprintf("prt_%08d", i), fmt.Sprintf(`{"type":"text","text":"p%d"}`, i))
	}
	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil || len(page.Turns) != 1 {
		t.Fatalf("%v %+v", err, page)
	}
	if page.Skipped != 1 || strings.Contains(page.Turns[0].Text, fmt.Sprintf("p%d", maxOpencodeParts+10)) {
		t.Fatalf("skipped %d, text %d bytes", page.Skipped, len(page.Turns[0].Text))
	}
}

func TestOpencodeCursorsAreBoundAndValidated(t *testing.T) {
	f := newOcFix(t)
	for i := 1; i <= 6; i++ {
		f.turn(i, int64(1000+i), "user", fmt.Sprintf("m%d", i))
	}
	r := f.reader()
	r.SetLimits(2, MaxPageBytes)
	page, err := r.Tail(ctxBG)
	if err != nil || page.Older == "" || !strings.HasPrefix(page.Older, "o1.") {
		t.Fatalf("%v %+v", err, page)
	}
	for name, cur := range map[string]string{
		"garbage":       "nonsense",
		"file cursor":   "t1.5.l.deadbeef",
		"flipped check": page.Older[:len(page.Older)-1] + map[bool]string{true: "1", false: "0"}[page.Older[len(page.Older)-1] == '0'],
		"other id":      strings.Replace(page.Older, "msg_00000005", "msg_00000004", 1),
		"negative time": "o1.-5.msg_00000001.00000000",
		"leading zero":  "o1.01000.msg_00000001.00000000",
		"bad row id":    "o1.1000.msg%2f.00000000",
		"empty":         "o1...",
		"extra part":    page.Older + ".x",
	} {
		if _, err := r.Before(ctxBG, cur); !errors.Is(err, ErrCursor) {
			t.Fatalf("%s: before: %v", name, err)
		}
		if _, err := r.After(ctxBG, cur); !errors.Is(err, ErrCursor) {
			t.Fatalf("%s: after: %v", name, err)
		}
	}
	// A cursor from another session id is refused.
	other := encodeRowCursor("opencode", ocOtherSession, ocPos{t: 1000, id: "msg_00000003"})
	if _, err := r.Before(ctxBG, other); !errors.Is(err, ErrCursor) {
		t.Fatalf("other session cursor: %v", err)
	}
	// A line cursor is not a row cursor, and the reverse.
	line := encodeCursor("opencode", ocSession, cursor{off: 4})
	if _, err := r.After(ctxBG, line); !errors.Is(err, ErrCursor) {
		t.Fatalf("line cursor: %v", err)
	}
	// A well formed cursor past the end is just empty.
	far := encodeRowCursor("opencode", ocSession, ocPos{t: 9_999_999_999_999, id: "msg_zzzz"})
	p, err := r.After(ctxBG, far)
	if err != nil || len(p.Turns) != 0 || p.Newer != far {
		t.Fatalf("%v %+v", err, p)
	}
}

func TestOpencodeHoldsUnfinishedNewestMessage(t *testing.T) {
	f := newOcFix(t)
	f.turn(1, 1000, "user", "question")
	// The assistant message exists and has a part, but is not complete.
	f.message("msg_00000002", 1001, ocMsgJSON("assistant", false))
	f.part("msg_00000002", "prt_00000002_0", `{"type":"text","text":"partial answer"}`)
	r := f.reader()
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(texts(page)); got != "[question]" {
		t.Fatalf("unfinished message returned: %s", got)
	}
	// The forward cursor stays before it.
	p, err := r.After(ctxBG, page.Newer)
	if err != nil || len(p.Turns) != 0 {
		t.Fatalf("%v %+v", err, p)
	}
	cur := p.Newer
	// It completes; it is returned once, then not again.
	f.exec("UPDATE message SET data = ? WHERE id = 'msg_00000002'", ocMsgJSON("assistant", true))
	p, err = r.After(ctxBG, cur)
	if err != nil || fmt.Sprint(texts(p)) != "[partial answer]" {
		t.Fatalf("%v %v", err, texts(p))
	}
	again, err := r.After(ctxBG, p.Newer)
	if err != nil || len(again.Turns) != 0 {
		t.Fatalf("repeat: %v %v", err, texts(again))
	}
	// A user message whose parts have not been written yet is held the same way.
	f.message("msg_00000003", 1002, ocMsgJSON("user", true))
	held, err := r.After(ctxBG, again.Newer)
	if err != nil || len(held.Turns) != 0 {
		t.Fatalf("%v %v", err, texts(held))
	}
	f.part("msg_00000003", "prt_00000003_0", `{"type":"text","text":"late parts"}`)
	got, err := r.After(ctxBG, held.Newer)
	if err != nil || fmt.Sprint(texts(got)) != "[late parts]" {
		t.Fatalf("%v %v", err, texts(got))
	}
	// An unfinished message that something newer follows is final: it never
	// blocks the stream (a crashed turn must not hide everything after it).
	f.message("msg_00000004", 1003, ocMsgJSON("assistant", false))
	f.part("msg_00000004", "prt_00000004_0", `{"type":"text","text":"abandoned"}`)
	f.turn(5, 1004, "user", "next question")
	rest, err := r.After(ctxBG, got.Newer)
	if err != nil || fmt.Sprint(texts(rest)) != "[abandoned next question]" {
		t.Fatalf("%v %v", err, texts(rest))
	}
}

func TestOpencodeStopsAtBudgetsAndSaysSo(t *testing.T) {
	f := newOcFix(t)
	for i := 1; i <= 40; i++ {
		f.turn(i, int64(1000+i), "user", strings.Repeat("z", 1000))
	}
	r := f.reader()
	r.readBudget = 5000
	page, err := r.Tail(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if !page.Bounded || len(page.Turns) == 0 || len(page.Turns) >= 40 || page.Older == "" {
		t.Fatalf("page: %d turns bounded=%v older=%q", len(page.Turns), page.Bounded, page.Older)
	}
	// Resuming from its cursor continues without repeating.
	r.readBudget = defaultReadBudget
	rest, err := r.Before(ctxBG, page.Older)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, id := range append(ids(page), ids(rest)...) {
		if seen[id] {
			t.Fatalf("%s twice", id)
		}
		seen[id] = true
	}
	if len(seen) != 40 {
		t.Fatalf("%d turns across both pages", len(seen))
	}
	// The scan cap bounds a session of rows that yield no turn.
	g := newOcFix(t)
	g.exec("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?) INSERT INTO message (id, session_id, time_created, time_updated, data) SELECT printf('msg_%08d', i), ?, 1000 + i, 1, ? FROM n",
		maxOpencodeScan+500, ocSession, ocMsgJSON("user", true))
	g.exec("INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) SELECT printf('prt_%08d', rowid), id, session_id, 1, 1, '{\"type\":\"step-start\"}' FROM message")
	gp, err := g.reader().Tail(ctxBG)
	if err != nil || !gp.Bounded || len(gp.Turns) != 0 || gp.Older == "" {
		t.Fatalf("scan cap: %v %+v", err, gp)
	}
}

func TestOpencodeSummary(t *testing.T) {
	f := newOcFix(t)
	for i := 1; i <= 7; i++ {
		f.turn(i, int64(1000+i), "user", fmt.Sprintf("message %d with ghp_%s", i, strings.Repeat("aB3dE5gH7", 4)))
	}
	r := f.reader()
	idx, err := r.Summary(ctxBG)
	if err != nil {
		t.Fatal(err)
	}
	if idx.Turns != 7 || !idx.TurnsExact || idx.AdapterVersion != "opencode/1" || idx.LastTurnAt == "" || idx.Bytes <= 0 || idx.Degraded {
		t.Fatalf("summary %+v", idx)
	}
	if !strings.HasPrefix(idx.Digest, "message 7") || strings.Contains(idx.Digest, "aB3dE5gH7") {
		t.Fatalf("digest %q", idx.Digest)
	}
	// A longer session reports a lower bound.
	g := newOcFix(t)
	g.exec("WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?) INSERT INTO message (id, session_id, time_created, time_updated, data) SELECT printf('msg_%08d', i), ?, 1000 + i, 1, ? FROM n",
		maxSummaryRows+100, ocSession, ocMsgJSON("user", true))
	g.exec("INSERT INTO part (id, message_id, session_id, time_created, time_updated, data) SELECT printf('prt_%08d', rowid), id, session_id, 1, 1, '{\"type\":\"text\",\"text\":\"x\"}' FROM message")
	big, err := g.reader().Summary(ctxBG)
	if err != nil || big.TurnsExact || big.Turns != maxSummaryRows {
		t.Fatalf("%v %+v", err, big)
	}
}

func TestOpencodeQueriesUseTheIndexes(t *testing.T) {
	f := newOcFix(t)
	d := f.db()
	explain := func(q string, args ...any) string {
		rows, err := d.db.QueryContext(ctxBG, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		return strings.Join(plan, " | ")
	}
	for _, desc := range []bool{true, false} {
		for _, bounded := range []bool{false, true} {
			args := []any{int64(1), ocSession}
			if bounded {
				args = append(args, int64(5), "msg_00000003")
			}
			args = append(args, 50)
			plan := explain(messageQuery(desc, bounded), args...)
			if !strings.Contains(plan, "message_session_time_created_id_idx") || strings.Contains(plan, "SCAN message") ||
				strings.Contains(plan, "TEMP B-TREE") {
				t.Fatalf("desc=%v bounded=%v: %s", desc, bounded, plan)
			}
			if bounded && !strings.Contains(plan, "time_created") {
				t.Fatalf("bound is not part of the index search: %s", plan)
			}
		}
	}
	plan := explain(partsQuery, int64(1), "msg_00000003", 257)
	if !strings.Contains(plan, "part_message_id_id_idx") || strings.Contains(plan, "SCAN part") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("parts: %s", plan)
	}
	plan = explain("SELECT version FROM session WHERE id = ?", ocSession)
	if strings.Contains(plan, "SCAN") {
		t.Fatalf("session lookup: %s", plan)
	}
}

func TestOpencodeBusyWriterIsToleratedBriefly(t *testing.T) {
	f := newOcFix(t)
	f.turn(1, 1000, "user", "hello")
	r := f.reader()
	// An open write transaction in WAL mode does not block a reader.
	tx, err := f.w.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO message (id, session_id, time_created, time_updated, data) VALUES ('msg_00000009', ?, 9, 9, '{}')", ocSession); err != nil {
		t.Fatal(err)
	}
	page, err := r.Tail(ctxBG)
	if err != nil || len(page.Turns) != 1 {
		t.Fatalf("read during a write transaction: %v %+v", err, page)
	}
	_ = tx.Rollback()
	// A cancelled context ends the read.
	ctx, cancel := context.WithCancel(ctxBG)
	cancel()
	if _, err := r.Tail(ctx); err == nil {
		t.Fatal("cancelled read succeeded")
	}
}

func TestOpencodeBusyHelperRetriesOnlyBusy(t *testing.T) {
	d := &OpencodeDB{}
	calls := 0
	err := d.retry(ctxBG, func() error { calls++; return errors.New("not busy") })
	if err == nil || calls != 1 {
		t.Fatalf("calls %d err %v", calls, err)
	}
	if busy(errors.New("database is locked")) {
		t.Fatal("a string is not a busy code")
	}
	var _ sql.Scanner
}

// bigMessage inserts an assistant message whose parts are each under the part
// cap but together over a small read budget.
func bigMessage(f *ocFix, ord int, created int64, parts, partBytes int) {
	id := fmt.Sprintf("msg_%08d", ord)
	f.message(id, created, ocMsgJSON("assistant", true))
	for i := 0; i < parts; i++ {
		f.part(id, fmt.Sprintf("prt_%08d_%d", ord, i), `{"type":"text","text":"`+strings.Repeat("b", partBytes)+`"}`)
	}
}

// overBudget is a session with a message bigger than the whole read budget,
// with older and newer messages around it.
func overBudget(t *testing.T, budget int64) *Reader {
	f := newOcFix(t)
	f.turn(1, 1000, "user", "first")
	bigMessage(f, 2, 2000, 3, 3<<20)
	f.turn(3, 3000, "user", "third")
	f.turn(4, 4000, "user", "fourth")
	r := f.reader()
	if err := r.SetReadBudget(budget); err != nil {
		t.Fatal(err)
	}
	return r
}

var overBudgets = map[string]int64{"8 MiB job budget": 8 << 20, "smallest budget": MinReadBudget}

// A message larger than the whole read budget must not stop paging: the first
// row of a walk is always returned, so a cursor always advances.
func TestOpencodeBeforePagesPastAMessageOverTheBudget(t *testing.T) {
	for name, budget := range overBudgets {
		t.Run(name, func(t *testing.T) {
			r := overBudget(t, budget)
			// The newest page stops before the big message (it is not the
			// first row of its walk), and the next page returns it and goes on.
			tail, err := r.Tail(ctxBG)
			if err != nil || fmt.Sprint(texts(tail)) != "[third fourth]" || tail.Older == "" || !tail.Bounded {
				t.Fatalf("tail: %v %+v", err, tail)
			}
			var got []string
			cur := tail.Older
			for i := 0; cur != ""; i++ {
				if i > 5 {
					t.Fatal("Before did not terminate")
				}
				p, err := r.Before(ctxBG, cur)
				if err != nil {
					t.Fatal(err)
				}
				if p.Older == cur {
					t.Fatalf("cursor did not move: %q", cur)
				}
				if len(p.Turns) == 0 && p.Older == "" && !p.StartReached {
					t.Fatalf("Before stopped short of the start: %+v", p)
				}
				if i == 0 && !(p.Bounded && p.Truncated) {
					t.Fatalf("first page not marked: %+v", p)
				}
				got = append(ids(p), got...)
				cur = p.Older
			}
			if !strings.Contains(strings.Join(got, ","), "msg_00000001") {
				t.Fatalf("never reached the oldest message: %v", got)
			}
			if budget == 8<<20 && !strings.Contains(strings.Join(got, ","), "msg_00000002") {
				t.Fatalf("big message not returned: %v", got)
			}
		})
	}
}

func TestOpencodeAfterFollowsPastAMessageOverTheBudget(t *testing.T) {
	for name, budget := range overBudgets {
		t.Run(name, func(t *testing.T) {
			r := overBudget(t, budget)
			cur := encodeRowCursor("opencode", ocSession, ocPos{t: 1000, id: "msg_00000001"})
			var fwd []string
			for i := 0; ; i++ {
				if i > 6 {
					t.Fatal("After did not terminate")
				}
				p, err := r.After(ctxBG, cur)
				if err != nil {
					t.Fatal(err)
				}
				if p.Newer == cur && p.More {
					t.Fatalf("After made no progress and asked to be called again: %+v", p)
				}
				if i == 0 && !(p.Bounded && p.Truncated) {
					t.Fatalf("first page not marked: %+v", p)
				}
				fwd = append(fwd, ids(p)...)
				cur = p.Newer
				if !p.More {
					break
				}
			}
			joined := strings.Join(fwd, ",")
			if !strings.HasSuffix(joined, "msg_00000004") || !strings.Contains(joined, "msg_00000003") {
				t.Fatalf("follower stopped at %v", fwd)
			}
			if budget == 8<<20 && !strings.Contains(joined, "msg_00000002") {
				t.Fatalf("big message not returned: %v", fwd)
			}
		})
	}
}

// The size cap is in bytes, answered by SQLite from the stored length. A part
// of multi byte characters is over the cap by bytes even when its character
// count is under it.
func TestOpencodeSizeCheckCountsBytesOnLargePartsWithoutLoadingThem(t *testing.T) {
	f := newOcFix(t)
	f.turn(1, 1000, "user", "small")
	f.message("msg_00000002", 1001, ocMsgJSON("assistant", true))
	// 2.5 Mi characters of two bytes each: 5 MiB, over the 4 MiB cap.
	f.part("msg_00000002", "prt_00000002_0", `{"type":"text","text":"`+strings.Repeat("é", 5<<19)+`"}`)
	f.part("msg_00000002", "prt_00000002_1", `{"type":"text","text":"kept"}`)
	d := f.db()
	rows, err := d.db.QueryContext(ctxBG, partsQuery, int64(maxOpencodePartBytes), "msg_00000002", 10)
	if err != nil {
		t.Fatalf("octet_length is not available: %v", err)
	}
	type row struct {
		n    int64
		data sql.NullString
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.n, &r.data); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	rows.Close()
	if len(got) != 2 || got[0].n < 5<<20 || got[0].data.Valid || !got[1].data.Valid {
		t.Fatalf("size check: %+v", got)
	}
	page, err := f.reader().Tail(ctxBG)
	if err != nil || page.Skipped != 1 || fmt.Sprint(texts(page)) != "[small kept]" {
		t.Fatalf("%v %+v", err, page)
	}
}
