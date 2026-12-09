//go:build linux || darwin

package sessiontranscript

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpencodeV2ReaderCannotWrite(t *testing.T) {
	f := newOc2(t)
	f.turn(1, 1000, "user", "hello")
	d := f.db()
	if d.layout != ocLayoutV2 {
		t.Fatalf("layout %v", d.layout)
	}
	var queryOnly int
	if err := d.db.QueryRowContext(ctxBG, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 1 {
		t.Fatalf("query_only = %d (%v), want 1", queryOnly, err)
	}
	ins := "INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) VALUES ('msg_x', ?, 'user', 99, 1, 1, '{}')"
	if _, err := d.db.ExecContext(ctxBG, ins, ocSession); err == nil {
		t.Fatal("write through the reader's handle succeeded")
	}
	// query_only is one of two independent pins: with it switched off, the
	// read-only open flag must still refuse the write.
	if _, err := d.db.ExecContext(ctxBG, "PRAGMA query_only = 0"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO session_message (id, session_id, type, seq, time_created, time_updated, data) VALUES ('msg_y', 'x', 'user', 98, 1, 1, '{}')",
		"INSERT INTO session_part (message_id, session_id, ordinal, type, time_created, time_updated, data) VALUES ('msg_00000001', 'x', 9, 'text', 1, 1, '{}')",
		"UPDATE session_v2 SET version = '9'",
		"DELETE FROM session_message",
		"CREATE TABLE intruder (x)",
		"PRAGMA journal_mode = DELETE",
	} {
		if _, err := d.db.ExecContext(ctxBG, q); err == nil && !strings.HasPrefix(q, "PRAGMA") {
			t.Fatalf("%q succeeded with query_only off", q)
		}
	}
	var n int
	if err := f.w.QueryRow("SELECT count(*) FROM session_message").Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows after write attempts: %d %v", n, err)
	}
	var version string
	if err := f.w.QueryRow("SELECT version FROM session_v2").Scan(&version); err != nil || version != "2.4.5" {
		t.Fatalf("version %q %v", version, err)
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

func TestOpencodeV2ReadLeavesTheDatabaseByteIdentical(t *testing.T) {
	f := newOc2(t)
	for i := 1; i <= 30; i++ {
		f.turn(i, int64(1000+i), "user", fmt.Sprintf("m%d", i))
	}
	home, dbPath := snapshotDir(t, f.ocFix)
	dir := filepath.Dir(dbPath)
	before := dirState(t, dir)
	if len(before["opencode.db-wal"]) == 0 {
		t.Fatal("fixture has no uncheckpointed WAL frames")
	}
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
	for name := range after {
		if _, ok := before[name]; !ok && name != "opencode.db-shm" {
			t.Fatalf("a read created %s", name)
		}
	}
}

// Whatever else a 2.x layout does, the reader degrades rather than guesses.
func TestOpencodeV2UnknownSchemaIsDegraded(t *testing.T) {
	mutate := map[string]struct {
		sql    string
		reason string
	}{
		"seq renamed":            {"ALTER TABLE session_message RENAME COLUMN seq TO sequence;", ReasonVersion},
		"data renamed":           {"ALTER TABLE session_message RENAME COLUMN data TO payload;", ReasonVersion},
		"type column missing":    {"DROP INDEX session_message_session_type_seq_idx; ALTER TABLE session_message DROP COLUMN type;", ReasonVersion},
		"part ordinal renamed":   {"ALTER TABLE session_part RENAME COLUMN ordinal TO position;", ReasonVersion},
		"session version gone":   {"ALTER TABLE session_v2 DROP COLUMN version;", ReasonVersion},
		"seq index not unique":   {"DROP INDEX session_message_session_seq_idx; CREATE INDEX session_message_session_seq_idx ON session_message (session_id, seq);", ReasonVersion},
		"seq index with others":  {"DROP INDEX session_message_session_seq_idx; CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message (session_id, seq, time_created);", ReasonVersion},
		"type index missing":     {"DROP INDEX session_message_session_type_seq_idx;", ReasonVersion},
		"part table missing":     {"DROP TABLE session_part;", ReasonVersion},
		"part key missing":       {"ALTER TABLE session_part RENAME TO old_part; CREATE TABLE session_part (message_id text, session_id text, ordinal integer, type text, data text);", ReasonVersion},
		"index with other order": {"DROP INDEX session_message_session_seq_idx; CREATE UNIQUE INDEX session_message_session_seq_idx ON session_message (seq, session_id);", ReasonVersion},
		"messages table gone":    {"DROP TABLE session_part; DROP TABLE session_message;", ReasonVersion},
		"no known table":         {"DROP TABLE session_part; DROP TABLE session_message; DROP TABLE session_v2;", ReasonShape},
	}
	for name, tc := range mutate {
		t.Run(name, func(t *testing.T) {
			f := newOc2(t)
			f.turn(1, 1000, "user", "kept")
			f.exec("PRAGMA foreign_keys = OFF")
			f.exec(tc.sql)
			d, err := OpenOpencode(f.home, os.Getuid(), ocSession)
			if tc.reason == ReasonShape {
				// Nothing is left that names the session: the schema is
				// unknown, and the session is not found either.
				if err == nil {
					d.Close()
				}
				if !errors.Is(err, ErrNotFound) && err != nil {
					t.Fatalf("open: %v", err)
				}
				return
			}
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

// A database that holds neither layout is degraded whatever the session id.
func TestOpencodeV2UnrecognizedDatabaseIsDegraded(t *testing.T) {
	f := newOcFix(t)
	f.turn(1, 1000, "user", "kept")
	f.exec("PRAGMA foreign_keys = OFF")
	f.exec("DROP TABLE part; DROP TABLE message; DROP TABLE session; CREATE TABLE unrelated (x)")
	d, err := OpenOpencode(f.home, os.Getuid(), ocSession)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	r, _ := NewDBReader(ocSession, d)
	page, err := r.Tail(ctxBG)
	if err != nil || !page.Degraded || page.DegradedReason != ReasonShape || len(page.Turns) != 0 {
		t.Fatalf("%v %+v", err, page)
	}
}

// The layout is chosen per session: a 2.x database still holds the 1.x tables.
func TestOpencodeV2LayoutIsChosenPerSession(t *testing.T) {
	mixed := newOcMixed
	read := func(t *testing.T, f *oc2) (Page, *OpencodeDB) {
		t.Helper()
		d := f.db()
		r, err := NewDBReader(ocSession, d)
		if err != nil {
			t.Fatal(err)
		}
		p, err := r.Tail(ctxBG)
		if err != nil {
			t.Fatal(err)
		}
		return p, d
	}
	t.Run("a session in the 2.x tables reads as 2.x", func(t *testing.T) {
		f := mixed(t)
		f.session2(ocSession, "2.4.5")
		f.turn(1, 1000, "user", "from v2")
		p, d := read(t, f)
		if d.layout != ocLayoutV2 || fmt.Sprint(texts(p)) != "[from v2]" || p.AdapterVersion != "opencode/2" || p.Degraded {
			t.Fatalf("%v %+v", d.layout, p)
		}
	})
	t.Run("a session only in the 1.x tables reads as 1.x", func(t *testing.T) {
		f := mixed(t)
		f.session(ocSession, "1.19.6")
		f.ocFix.turn(1, 1000, "user", "from v1")
		f.session2(ocOtherSession, "2.4.5")
		p, d := read(t, f)
		if d.layout != ocLayoutV1 || fmt.Sprint(texts(p)) != "[from v1]" || p.AdapterVersion != "opencode/1" || p.Degraded {
			t.Fatalf("%v %+v", d.layout, p)
		}
	})
	t.Run("a migrated session in both reads the 2.x rows, not stale 1.x ones", func(t *testing.T) {
		f := mixed(t)
		f.session(ocSession, "1.19.6")
		f.ocFix.turn(1, 1000, "user", "STALE-V1-SENTINEL")
		f.session2(ocSession, "1.19.6")
		f.turn(1, 1000, "user", "migrated")
		p, d := read(t, f)
		// The version on the row is the release that created the session.
		if d.layout != ocLayoutV2 || fmt.Sprint(texts(p)) != "[migrated]" || p.Degraded {
			t.Fatalf("%v %+v", d.layout, p)
		}
	})
	t.Run("a session in neither is not found", func(t *testing.T) {
		f := mixed(t)
		f.session2(ocOtherSession, "2.4.5")
		if _, err := OpenOpencode(f.home, os.Getuid(), ocSession); !errors.Is(err, ErrNotFound) {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("1.x tables that cannot be read leave a missing 2.x session degraded, not absent", func(t *testing.T) {
		f := mixed(t)
		f.session2(ocOtherSession, "2.4.5")
		f.exec("DROP INDEX message_session_time_created_id_idx")
		d, err := OpenOpencode(f.home, os.Getuid(), ocSession)
		if err != nil {
			t.Fatalf("err %v", err)
		}
		defer d.Close()
		if d.degraded != ReasonShape {
			t.Fatalf("degraded %q", d.degraded)
		}
	})
	t.Run("a broken 1.x layout does not stop a 2.x session", func(t *testing.T) {
		f := mixed(t)
		f.session2(ocSession, "2.4.5")
		f.turn(1, 1000, "user", "still read")
		f.exec("DROP INDEX message_session_time_created_id_idx")
		p, d := read(t, f)
		if d.layout != ocLayoutV2 || fmt.Sprint(texts(p)) != "[still read]" {
			t.Fatalf("%v %+v", d.layout, p)
		}
	})
}

// newOcMixed is a 2.x database that still holds the 1.x tables.
func newOcMixed(t *testing.T) *oc2 {
	t.Helper()
	f := &oc2{newOcFixWith(t, "schema.sql", "schema_v2.sql")}
	f.exec("INSERT INTO project (id, worktree, time_created, time_updated) VALUES ('prj', '/work', 1, 1)")
	return f
}

// The 2.x importer copies 1.x sessions into session_v2 and leaves the 1.x rows
// in place. When the 2.x tables cannot be read (session_part arrives in a later
// migration than session_v2), a session that is in session_v2 must be reported
// degraded, never read from its stale 1.x copy.
func TestOpencodeV2UnreadableLayoutNeverFallsBackToTheStaleCopy(t *testing.T) {
	broken := map[string]string{
		"seq index not unique": "DROP INDEX session_message_session_seq_idx; CREATE INDEX session_message_session_seq_idx ON session_message (session_id, seq);",
		"seq renamed":          "ALTER TABLE session_message RENAME COLUMN seq TO sequence;",
		"part table missing":   "DROP TABLE session_part;",
	}
	for name, sql := range broken {
		t.Run(name, func(t *testing.T) {
			f := newOcMixed(t)
			f.exec("PRAGMA foreign_keys = OFF")
			f.session(ocSession, "1.19.6")
			f.ocFix.turn(1, 1000, "user", "STALE-V1-SENTINEL")
			f.session2(ocSession, "1.19.6")
			f.msg("msg_00000001", 1, "user", 1000, oc2User(1000, "migrated"))
			f.exec(sql)
			d, err := OpenOpencode(f.home, os.Getuid(), ocSession)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer d.Close()
			if d.layout == ocLayoutV1 || d.degraded != ReasonVersion {
				t.Fatalf("layout %v degraded %q", d.layout, d.degraded)
			}
			r, _ := NewDBReader(ocSession, d)
			page, err := r.Tail(ctxBG)
			raw, _ := json.Marshal(page)
			if err != nil || !page.Degraded || page.DegradedReason != ReasonVersion || len(page.Turns) != 0 || strings.Contains(string(raw), "STALE") {
				t.Fatalf("%v %s", err, raw)
			}
		})
		t.Run(name+", session only in the 1.x tables", func(t *testing.T) {
			// The importer never copied this one: it is still read as 1.x.
			f := newOcMixed(t)
			f.exec("PRAGMA foreign_keys = OFF")
			f.session(ocSession, "1.19.6")
			f.ocFix.turn(1, 1000, "user", "only in v1")
			f.session2(ocOtherSession, "2.4.5")
			f.exec(sql)
			d, err := OpenOpencode(f.home, os.Getuid(), ocSession)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer d.Close()
			if d.layout != ocLayoutV1 || d.degraded != "" {
				t.Fatalf("layout %v degraded %q", d.layout, d.degraded)
			}
		})
	}
}

func TestOpencodeV2SessionVersion(t *testing.T) {
	// The version is the release that created the session. A 1.x session moved
	// into the 2.x tables is read as 2.x; a major this adapter was not written
	// for degrades, and is still read.
	for version, degraded := range map[string]bool{"2.4.5": false, "2.0.0": false, "1.19.6": false, "3.0.0": true, "": true, "local": true} {
		f := newOc2(t)
		f.exec("UPDATE session_v2 SET version = ?", version)
		f.turn(1, 1000, "user", "still read")
		page, err := f.reader().Tail(ctxBG)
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

// The data of a row that is not conversation is never selected, whatever its
// size: the CASE names the two types. A small shell run, notice or compaction
// row still comes back with a nil data and its true size.
func TestOpencodeV2NonConversationDataIsNeverSelected(t *testing.T) {
	f := newOc2(t)
	f.turn(1, 1000, "user", "kept")
	for i, typ := range []string{"shell", "system", "synthetic", "skill", "compaction", "idle", "agent-switched", "model-switched", "location-switched"} {
		f.msg(fmt.Sprintf("msg_%08d", 10+i), int64(10+i), typ, 1100, `{"text":"NONCONVERSATION-SENTINEL"}`)
	}
	d := f.db()
	tx, err := d.db.BeginTx(ctxBG, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := d.messagesV2(ctxBG, tx, ocSession, false, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 {
		t.Fatalf("%d rows", len(rows))
	}
	for _, row := range rows {
		switch row.kind {
		case "user":
			if row.data == nil {
				t.Fatalf("the user row's data was not selected")
			}
		default:
			if row.data != nil || row.size == 0 {
				t.Fatalf("%s row: data selected=%v size=%d", row.kind, row.data != nil, row.size)
			}
		}
	}
}

func TestOpencodeV2QueriesUseTheIndexes(t *testing.T) {
	f := newOc2(t)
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
				args = append(args, int64(5))
			}
			args = append(args, 50)
			plan := explain(messageQueryV2(desc, bounded), args...)
			if !strings.Contains(plan, "session_message_session_seq_idx") || strings.Contains(plan, "SCAN session_message") ||
				strings.Contains(plan, "TEMP B-TREE") {
				t.Fatalf("desc=%v bounded=%v: %s", desc, bounded, plan)
			}
			if bounded && !strings.Contains(plan, "seq") {
				t.Fatalf("bound is not part of the index search: %s", plan)
			}
		}
	}
	plan := explain(partsQueryV2, int64(1), "msg_00000003", 257)
	if !strings.Contains(plan, "SEARCH session_part") || !strings.Contains(plan, "sqlite_autoindex_session_part") || strings.Contains(plan, "SCAN") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("parts: %s", plan)
	}
	plan = explain(laterTurnQueryV2, ocSession, 5)
	if !strings.Contains(plan, "SEARCH session_message") || strings.Contains(plan, "SCAN") || strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("lookahead: %s", plan)
	}
	if !strings.Contains(plan, "session_message_session_type_seq_idx") {
		t.Fatalf("lookahead is not on the (session_id, type, seq) index: %s", plan)
	}
	plan = explain("SELECT version FROM session_v2 WHERE id = ?", ocSession)
	if strings.Contains(plan, "SCAN") {
		t.Fatalf("session lookup: %s", plan)
	}
}

// The 2.x layout reads the same one file. Nothing else beside it is opened,
// including the database 2.x imports old sessions from.
func TestOpencodeV2OpensOnlyTheDatabase(t *testing.T) {
	f := newOc2(t)
	f.turn(1, 1000, "user", "mine")
	for _, rel := range []string{
		".local/share/opencode/auth.json",
		".local/share/opencode/opencode-next.db",
		".local/share/opencode/opencode-dev.db",
		".local/share/opencode/credential",
		".config/opencode/opencode.json",
	} {
		p := filepath.Join(f.home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"access":"PLANTED-CRED"}`), 0); err != nil {
			t.Fatal(err)
		}
		if allowedRel("opencode", ocTestID, rel) {
			t.Fatalf("%q was allowed", rel)
		}
	}
	page, err := f.reader().Tail(ctxBG)
	if err != nil || len(page.Turns) != 1 {
		t.Fatalf("%v %+v", err, page)
	}
	if !allowedRel("opencode", ocTestID, ".local/share/opencode/opencode.db") {
		t.Fatal("the database path was refused")
	}
}

func TestOpencodeV2AdapterRecordsItsSource(t *testing.T) {
	if opencodeAdapterV2.tag != "opencode/2" || opencodeAdapterV2.tested != "2.4.5" {
		t.Fatalf("adapter %+v", opencodeAdapterV2)
	}
	if !strings.Contains(opencodeSchemaSourceV2, "v2.4.5") || !strings.Contains(opencodeSchemaSourceV2, "891bb1ba27226896e237752663fa4d9e5067ed1d") {
		t.Fatal(opencodeSchemaSourceV2)
	}
	raw, err := os.ReadFile("testdata/opencode/SOURCE.txt")
	if err != nil || !strings.Contains(string(raw), "v2.4.5 891bb1ba27226896e237752663fa4d9e5067ed1d") {
		t.Fatalf("fixture source note: %v", err)
	}
	for _, v := range []string{"2.4.5", "2.0.0", "1.19.6"} {
		if !opencodeAdapterV2.supported(v) {
			t.Fatalf("%s unsupported", v)
		}
	}
	for _, v := range []string{"3.0.0", "", "local", "0.9.0"} {
		if opencodeAdapterV2.supported(v) {
			t.Fatalf("%s supported", v)
		}
	}
	if opencodeAdapter.tag != "opencode/1" || opencodeAdapter.supported("2.4.5") {
		t.Fatal("the 1.x adapter changed")
	}
}
