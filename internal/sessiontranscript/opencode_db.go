package sessiontranscript

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"modernc.org/sqlite"

	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
)

// OpencodeDB is an opened opencode database, read only. It holds one
// connection. The reader never writes, checkpoints or vacuums: the file is
// opened with the SQLite open flag read-only (`mode=ro`) and, independently,
// with `query_only`, so either alone would refuse a write. A WAL that the
// owning opencode process is writing is read in place; if the -shm index must
// be created for a database nobody else has open, that sidecar is the only
// thing a read can add to the directory.
type OpencodeDB struct {
	db   *sql.DB
	file *os.File // pins the inode that was checked
	// degraded is the fixed reason the schema is not one this adapter reads.
	degraded string
	// version is the opencode version recorded on the session row.
	version string
	// now is a test seam.
	now func() time.Time
}

// Close releases the connection and the pinned descriptor.
func (d *OpencodeDB) Close() error {
	err := d.db.Close()
	if d.file != nil {
		if e := d.file.Close(); err == nil {
			err = e
		}
	}
	return err
}

// opencodeDSN builds the read-only URI. Every pragma is part of the DSN so that
// any connection the pool opens has it. `immutable` is deliberately not used: a
// live writer's changes must stay visible.
func opencodeDSN(path string) string {
	u := url.URL{Scheme: "file", Path: path}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Add("_pragma", "query_only(1)")
	q.Add("_pragma", "busy_timeout(1500)")
	// url.Values.Encode escapes the parentheses of the pragma values, which the
	// driver decodes again.
	return u.String() + "?" + q.Encode()
}

// OpenOpencode opens the one database path the opencode adapter may read, for
// the session id a lane binding named. home and uid come from the caller, never
// from a remote request. No other file in the data directory is opened: the
// sibling credentials (auth.json) and the database's own sidecars are not
// named by the allowlist.
//
// The path is checked as the other adapters check theirs (owned parents, no
// links, an owned regular file, all pinned through os.Root), then SQLite opens
// it by name, because it must derive the -wal and -shm names itself. After the
// open the path must still be the file that was checked. The window between
// the two is the one a path based open cannot close; it is reachable only by
// the same account, which this reader does not defend against.
func OpenOpencode(home string, uid int, id string) (*OpencodeDB, error) {
	if !opencodeSessionID.MatchString(id) {
		return nil, ErrRefused
	}
	if !sessionsearch.OwnerSupported(uid) || !pathIsAbs(home) {
		return nil, ErrUnavailable
	}
	if !allowedRel("opencode", id, opencodeDBRel) {
		return nil, ErrRefused
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer root.Close()
	before, err := root.Lstat(opencodeDBRel)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, ErrUnavailable
	}
	if before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
		return nil, ErrRefused
	}
	if beforeOpen != nil {
		beforeOpen()
	}
	f, err := sessionsearch.OpenOwned(root, opencodeDBRel, uid, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, ErrRefused
	}
	pinned, err := f.Stat()
	if err != nil || !os.SameFile(before, pinned) {
		_ = f.Close()
		return nil, ErrRefused
	}
	path := filepath.Join(home, filepath.FromSlash(opencodeDBRel))
	db, err := sql.Open("sqlite", opencodeDSN(path))
	if err != nil {
		_ = f.Close()
		return nil, ErrUnavailable
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(0)
	d := &OpencodeDB{db: db, file: f, now: time.Now}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.retry(ctx, func() error { return db.PingContext(ctx) }); err != nil {
		_ = d.Close()
		return nil, ErrUnavailable
	}
	// The connection is open: the name must still be the checked file.
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(pinned, after) {
		_ = d.Close()
		return nil, ErrRefused
	}
	if err := d.probe(ctx, id); err != nil {
		_ = d.Close()
		return nil, err
	}
	return d, nil
}

// retry runs f again for a short, bounded time while the database reports busy
// or locked. A writer that holds the lock for longer is not waited on.
func (d *OpencodeDB) retry(ctx context.Context, f func() error) error {
	var err error
	for try := 0; try < maxOpencodeBusyTries; try++ {
		if err = f(); err == nil || !busy(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(try+1) * 40 * time.Millisecond):
		}
	}
	return err
}

func busy(err error) bool {
	var e *sqlite.Error
	if errors.As(err, &e) {
		switch e.Code() & 0xff {
		case 5, 6: // SQLITE_BUSY, SQLITE_LOCKED
			return true
		}
	}
	return false
}

// The v1 schema this adapter reads, by table and column. A column list is a
// minimum: extra columns are normal.
var opencodeColumns = map[string][]string{
	"session": {"id", "version"},
	"message": {"id", "session_id", "time_created", "data"},
	"part":    {"id", "message_id", "data"},
}

// opencodeIndexes names the indexes a bounded query needs, as column
// sequences. Without them the same query would scan the whole table, so a
// database that lacks one is not read.
var opencodeIndexes = map[string][]string{
	"message": {"session_id", "time_created", "id"},
	"part":    {"message_id", "id"},
}

// probe checks the schema against the mapped release and, when it matches,
// reads the session row. A different layout sets degraded and returns nil, so
// the reader reports it instead of failing. A missing session is ErrNotFound
// only when the schema is understood.
func (d *OpencodeDB) probe(ctx context.Context, id string) error {
	have := map[string]bool{}
	var rows *sql.Rows
	err := d.retry(ctx, func() (e error) {
		rows, e = d.db.QueryContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('session','message','part','session_v2')`)
		return e
	})
	if err != nil {
		return ErrUnavailable
	}
	for rows.Next() {
		var name string
		if rows.Scan(&name) == nil {
			have[name] = true
		}
	}
	if rows.Err() != nil {
		_ = rows.Close()
		return ErrUnavailable
	}
	_ = rows.Close()
	for table, want := range opencodeColumns {
		if !have[table] {
			d.degraded = ReasonShape
			if have["session_v2"] {
				d.degraded = ReasonVersion
			}
			return nil
		}
		cols, err := d.names(ctx, `SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			return ErrUnavailable
		}
		for _, c := range want {
			if !cols[c] {
				d.degraded = ReasonShape
				return nil
			}
		}
	}
	for table, want := range opencodeIndexes {
		ok, err := d.hasIndex(ctx, table, want)
		if err != nil {
			return ErrUnavailable
		}
		if !ok {
			d.degraded = ReasonShape
			return nil
		}
	}
	var version sql.NullString
	err = d.retry(ctx, func() error {
		return d.db.QueryRowContext(ctx, `SELECT version FROM session WHERE id = ?`, id).Scan(&version)
	})
	if errors.Is(err, sql.ErrNoRows) {
		if have["session_v2"] {
			var one int
			e := d.db.QueryRowContext(ctx, `SELECT 1 FROM session_v2 WHERE id = ?`, id).Scan(&one)
			if e == nil {
				d.degraded = ReasonVersion
				return nil
			}
		}
		return ErrNotFound
	}
	if err != nil {
		return ErrUnavailable
	}
	d.version = version.String
	return nil
}

func (d *OpencodeDB) names(ctx context.Context, query string, arg any) (map[string]bool, error) {
	var rows *sql.Rows
	err := d.retry(ctx, func() (e error) { rows, e = d.db.QueryContext(ctx, query, arg); return e })
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

// hasIndex reports whether table has an index whose leading columns are want.
func (d *OpencodeDB) hasIndex(ctx context.Context, table string, want []string) (bool, error) {
	var rows *sql.Rows
	err := d.retry(ctx, func() (e error) {
		rows, e = d.db.QueryContext(ctx, `SELECT name FROM pragma_index_list(?)`, table)
		return e
	})
	if err != nil {
		return false, err
	}
	var indexes []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return false, err
		}
		indexes = append(indexes, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()
	for _, index := range indexes {
		cols, err := d.indexColumns(ctx, index)
		if err != nil {
			return false, err
		}
		if len(cols) >= len(want) && strings.Join(cols[:len(want)], ",") == strings.Join(want, ",") {
			return true, nil
		}
	}
	return false, nil
}

func (d *OpencodeDB) indexColumns(ctx context.Context, index string) ([]string, error) {
	var rows *sql.Rows
	err := d.retry(ctx, func() (e error) {
		rows, e = d.db.QueryContext(ctx, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, index)
		return e
	})
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name sql.NullString
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols = append(cols, name.String)
	}
	return cols, rows.Err()
}

// ocPos is a row position: creation time, then the row id as the tiebreak. It
// is exclusive when used as a bound.
type ocPos struct {
	t  int64
	id string
}

func (p ocPos) less(q ocPos) bool { return p.t < q.t || (p.t == q.t && p.id < q.id) }

// ocRow is one message row as read. data is nil for a row whose JSON was over
// the cap, which is counted and skipped, and never copied into Go memory.
// The size comes from octet_length, which SQLite answers without reading the
// value, so an over-cap row is not read at all.
type ocRow struct {
	id      string
	created int64
	size    int64
	data    []byte
}

func (r ocRow) pos() ocPos { return ocPos{r.created, r.id} }

// messageQuery is the one message query. Its parameters are the row size cap,
// the session, the bound's time and id when bounded, and the limit.
func messageQuery(desc, bounded bool) string {
	q := `SELECT id, time_created, octet_length(data), CASE WHEN octet_length(data) <= ? THEN data END FROM message WHERE session_id = ?`
	op, order := ">", " ORDER BY time_created ASC, id ASC"
	if desc {
		op, order = "<", " ORDER BY time_created DESC, id DESC"
	}
	if bounded {
		q += " AND (time_created, id) " + op + " (?, ?)"
	}
	return q + order + " LIMIT ?"
}

// partsQuery reads one message's parts on the (message_id, id) index. Its
// parameters are the part size cap, the message and the limit.
const partsQuery = `SELECT octet_length(data), CASE WHEN octet_length(data) <= ? THEN data END FROM part WHERE message_id = ? ORDER BY id LIMIT ?`

// messages returns up to limit rows beyond pos in the given direction, from the
// session's (session_id, time_created, id) index. The comparison is a row
// value, so SQLite seeks into the index instead of scanning. A nil pos starts
// at that end.
func (d *OpencodeDB) messages(ctx context.Context, tx *sql.Tx, session string, desc bool, pos *ocPos, limit int) ([]ocRow, error) {
	q := messageQuery(desc, pos != nil)
	args := []any{int64(maxOpencodeMessageBytes), session}
	if pos != nil {
		args = append(args, pos.t, pos.id)
	}
	args = append(args, limit)
	var out []ocRow
	err := d.retry(ctx, func() error {
		out = out[:0]
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r ocRow
			var data sql.NullString
			if err := rows.Scan(&r.id, &r.created, &r.size, &data); err != nil {
				return err
			}
			if data.Valid {
				r.data = []byte(data.String)
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// parts returns the part rows of one message in id order, at most
// maxOpencodeParts of them, and whether more existed. A part over its cap, or
// that would take the message past room bytes (what is left of the call's read
// budget), is returned as nil and counted by the caller.
func (d *OpencodeDB) parts(ctx context.Context, tx *sql.Tx, message string, room int64) (data [][]byte, sizes int64, more, over bool, err error) {
	q := partsQuery
	err = d.retry(ctx, func() error {
		data, sizes, more, over = nil, 0, false, false
		rows, err := tx.QueryContext(ctx, q, int64(maxOpencodePartBytes), message, maxOpencodeParts+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n int64
			var raw sql.NullString
			if err := rows.Scan(&n, &raw); err != nil {
				return err
			}
			if len(data) == maxOpencodeParts {
				more = true
				break
			}
			switch {
			case !raw.Valid:
				data = append(data, nil)
			case sizes+n > room:
				data = append(data, nil)
				over = true
			default:
				data = append(data, []byte(raw.String))
				sizes += n
			}
		}
		return rows.Err()
	})
	return data, sizes, more, over, err
}

func formatPos(p ocPos) (string, string) {
	id := p.id
	if id == "" {
		id = "~"
	}
	return strconv.FormatInt(p.t, 10), id
}
