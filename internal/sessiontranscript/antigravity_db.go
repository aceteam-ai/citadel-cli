package sessiontranscript

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/sessionsearch"
)

// antigravitySQLOpen is a test seam. It is the only way this adapter reaches
// SQLite, so a test can prove the one path a conversation read asks for.
var antigravitySQLOpen = sql.Open

// AntigravityDB is an opened Antigravity conversation database, read only. It
// holds one connection. The reader never writes, checkpoints or vacuums: the
// file is opened with the SQLite open flag read-only (`mode=ro`) and,
// independently, with `query_only`, so either alone would refuse a write. A WAL
// that the owning Antigravity process is writing is read in place; if the -shm
// index must be created for a database nobody else has open, that sidecar is
// the only thing a read can add to the directory.
type AntigravityDB struct {
	db   *sql.DB
	file *os.File // pins the inode that was checked
	// degraded is the fixed reason the schema is not one this adapter reads.
	degraded string
	// version is the Antigravity version recorded on the conversation row.
	version string
}

// Close releases the connection and the pinned descriptor.
func (d *AntigravityDB) Close() error {
	err := d.db.Close()
	if d.file != nil {
		if e := d.file.Close(); err == nil {
			err = e
		}
	}
	return err
}

// OpenAntigravity opens the one conversation database the adapter may read, for
// the conversation id a lane binding named. home and uid come from the caller,
// never from a remote request.
//
// Only <state dir>/conversations/<id>.db is a candidate. The OAuth token file,
// the history file, per-conversation artifacts, the database's own sidecars
// and every other name in the state directory never match the allowlist, and
// this function never lists the directory. The path is checked as the other
// adapters check theirs (owned parents, no links, an owned regular file, all
// pinned through os.Root), then SQLite opens it by name, because it must derive
// the -wal and -shm names itself. After the open the path must still be the
// file that was checked. That window is reachable only by the same account,
// which this reader does not defend against.
func OpenAntigravity(home string, uid int, id string) (*AntigravityDB, error) {
	if !antigravityConversationID.MatchString(id) {
		return nil, ErrRefused
	}
	if !sessionsearch.OwnerSupported(uid) || !pathIsAbs(home) {
		return nil, ErrUnavailable
	}
	rel := antigravityConversationDBRel(id)
	if !allowedRel("antigravity", id, rel) {
		return nil, ErrRefused
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer root.Close()
	before, err := root.Lstat(rel)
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
	f, err := sessionsearch.OpenOwned(root, rel, uid, false)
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
	path := filepath.Join(home, filepath.FromSlash(rel))
	db, err := antigravitySQLOpen("sqlite", sqliteReadOnlyDSN(path))
	if err != nil {
		_ = f.Close()
		return nil, ErrUnavailable
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxLifetime(0)
	d := &AntigravityDB{db: db, file: f}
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
func (d *AntigravityDB) retry(ctx context.Context, f func() error) error {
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

// antigravityIndex is one index a bounded query needs, as a column sequence.
type antigravityIndex struct {
	table string
	cols  []string
}

// antigravityTables is the table, column and index shape this adapter reads. A
// column list is a minimum: extra columns are normal.
var antigravityTables = struct {
	columns map[string][]string
	indexes []antigravityIndex
}{
	columns: map[string][]string{
		"conversation": {"id", "version"},
		"message":      {"id", "conversation_id", "time_created", "data"},
		"part":         {"id", "message_id", "data"},
	},
	indexes: []antigravityIndex{
		{table: "message", cols: []string{"conversation_id", "time_created", "id"}},
		{table: "part", cols: []string{"message_id", "id"}},
	},
}

// antigravityStart is the position before the first row of a conversation.
func (d *AntigravityDB) startPos() antPos { return antPos{} }

// schemaOK reports whether every table, column and index of the mapping is
// present.
func (d *AntigravityDB) schemaOK(ctx context.Context, have map[string]bool) (bool, error) {
	for table, want := range antigravityTables.columns {
		if !have[table] {
			return false, nil
		}
		cols, err := d.names(ctx, `SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			return false, err
		}
		for _, c := range want {
			if !cols[c] {
				return false, nil
			}
		}
	}
	for _, want := range antigravityTables.indexes {
		ok, err := d.hasIndex(ctx, want)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// conversation looks the one conversation up and returns its recorded version.
func (d *AntigravityDB) conversation(ctx context.Context, id string) (string, bool, error) {
	var version sql.NullString
	err := d.retry(ctx, func() error {
		return d.db.QueryRowContext(ctx, `SELECT version FROM conversation WHERE id = ?`, id).Scan(&version)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return version.String, true, nil
}

// probe checks the schema against the mapping and finds the conversation row.
// A schema that is not the mapped shape sets degraded and returns nil, so the
// reader reports it instead of failing. A missing conversation row is
// ErrNotFound only when the schema is understood.
func (d *AntigravityDB) probe(ctx context.Context, id string) error {
	have := map[string]bool{}
	var rows *sql.Rows
	err := d.retry(ctx, func() (e error) {
		rows, e = d.db.QueryContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name IN ('conversation','message','part')`)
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
	ok, err := d.schemaOK(ctx, have)
	if err != nil {
		return ErrUnavailable
	}
	if !ok {
		d.degraded = ReasonShape
		return nil
	}
	version, found, err := d.conversation(ctx, id)
	if err != nil {
		return ErrUnavailable
	}
	if !found {
		return ErrNotFound
	}
	d.version = version
	return nil
}

func (d *AntigravityDB) names(ctx context.Context, query string, arg any) (map[string]bool, error) {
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

// hasIndex reports whether the table has an index whose leading columns are
// want.cols.
func (d *AntigravityDB) hasIndex(ctx context.Context, want antigravityIndex) (bool, error) {
	var rows *sql.Rows
	err := d.retry(ctx, func() (e error) {
		rows, e = d.db.QueryContext(ctx, `SELECT name FROM pragma_index_list(?)`, want.table)
		return e
	})
	if err != nil {
		return false, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return false, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()
	for _, name := range names {
		cols, err := d.indexColumns(ctx, name)
		if err != nil {
			return false, err
		}
		if len(cols) < len(want.cols) || strings.Join(cols[:len(want.cols)], ",") != strings.Join(want.cols, ",") {
			continue
		}
		return true, nil
	}
	return false, nil
}

func (d *AntigravityDB) indexColumns(ctx context.Context, index string) ([]string, error) {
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

// antPos is a row position: creation time, then the row id as the tiebreak. It
// is exclusive when used as a bound.
type antPos struct {
	t  int64
	id string
}

func (p antPos) less(q antPos) bool { return p.t < q.t || (p.t == q.t && p.id < q.id) }

// antRow is one message row as read. data is nil for a row whose JSON was over
// the cap, which is counted and skipped, and never copied into Go memory. The
// size comes from octet_length, which SQLite answers without reading the value,
// so an over-cap row is not read at all.
type antRow struct {
	id      string
	created int64
	size    int64
	data    []byte
	at      antPos
}

func (r antRow) pos() antPos { return r.at }

// antMessageQuery is the one message query. Its parameters are the row size
// cap, the conversation, the bound's time and id when bounded, and the limit.
func antMessageQuery(desc, bounded bool) string {
	q := `SELECT id, time_created, octet_length(data), CASE WHEN octet_length(data) <= ? THEN data END FROM message WHERE conversation_id = ?`
	op, order := ">", " ORDER BY time_created ASC, id ASC"
	if desc {
		op, order = "<", " ORDER BY time_created DESC, id DESC"
	}
	if bounded {
		q += " AND (time_created, id) " + op + " (?, ?)"
	}
	return q + order + " LIMIT ?"
}

// antPartsQuery reads one message's parts on the (message_id, id) index. Its
// parameters are the part size cap, the message and the limit.
const antPartsQuery = `SELECT octet_length(data), CASE WHEN octet_length(data) <= ? THEN data END FROM part WHERE message_id = ? ORDER BY id LIMIT ?`

// messages returns up to limit rows beyond pos in the given direction, from the
// conversation's (conversation_id, time_created, id) index. The comparison is a
// row value, so SQLite seeks into the index instead of scanning.
func (d *AntigravityDB) messages(ctx context.Context, tx *sql.Tx, conversation string, desc bool, pos *antPos, limit int) ([]antRow, error) {
	q := antMessageQuery(desc, pos != nil)
	args := []any{int64(maxAntigravityMessageBytes), conversation}
	if pos != nil {
		args = append(args, pos.t, pos.id)
	}
	args = append(args, limit)
	var out []antRow
	err := d.retry(ctx, func() error {
		out = out[:0]
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r antRow
			var data sql.NullString
			if err := rows.Scan(&r.id, &r.created, &r.size, &data); err != nil {
				return err
			}
			if data.Valid {
				r.data = []byte(data.String)
			}
			r.at = antPos{r.created, r.id}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// parts returns the part rows of one message in id order, at most
// maxAntigravityParts of them, and whether more existed. A part over its cap,
// or that would take the message past room bytes, is returned as nil and
// counted by the caller.
func (d *AntigravityDB) parts(ctx context.Context, tx *sql.Tx, message string, room int64) (data [][]byte, sizes int64, more, over bool, err error) {
	err = d.retry(ctx, func() error {
		data, sizes, more, over = nil, 0, false, false
		rows, err := tx.QueryContext(ctx, antPartsQuery, int64(maxAntigravityPartBytes), message, maxAntigravityParts+1)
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
			if len(data) == maxAntigravityParts {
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

func formatAntPos(p antPos) (string, string) {
	id := p.id
	if id == "" {
		id = "~"
	}
	return strconv.FormatInt(p.t, 10), id
}
