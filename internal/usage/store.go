package usage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// schemaVersion is the current job_usage schema version, tracked in SQLite's
// PRAGMA user_version. v2 (aceteam#10876 C7) adds the work-attribution + typed-
// unit + receipt columns; v3 (citadel-cli#1287) adds the flow-attribution columns
// (flow_run_id / flow_node_id / delegated_node_id / node_uid / receipt_ids); v4
// (aceteam#11146 / citadel-cli#1291) adds the signed work-receipt bodies
// (receipts_json / receipts_truncated) so they survive the build -> Insert ->
// QueryUnsynced -> publish path and reach central's attestor. A fresh DB is
// created at the current version; an existing older DB is migrated idempotently by
// migrateSchema. This is a node-local SQLite file — no external migration tooling
// is involved, and every added column is NOT NULL DEFAULT ” so an OLDER binary
// reopening a newer DB still reads and writes cleanly.
const schemaVersion = 5

// schema is the full current-version table (applied to a fresh DB). An existing
// older DB is upgraded by migrateSchema's ADD COLUMN path, not by re-running this.
const schema = `
CREATE TABLE IF NOT EXISTS job_usage (
    id                      INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id                  TEXT NOT NULL UNIQUE,
    job_type                TEXT NOT NULL,
    backend                 TEXT NOT NULL DEFAULT '',
    model                   TEXT NOT NULL DEFAULT '',
    status                  TEXT NOT NULL,
    started_at              TEXT NOT NULL,
    completed_at            TEXT NOT NULL,
    duration_ms             INTEGER NOT NULL,
    prompt_tokens           INTEGER NOT NULL DEFAULT 0,
    completion_tokens       INTEGER NOT NULL DEFAULT 0,
    total_tokens            INTEGER NOT NULL DEFAULT 0,
    request_bytes           INTEGER NOT NULL DEFAULT 0,
    response_bytes          INTEGER NOT NULL DEFAULT 0,
    error_message           TEXT NOT NULL DEFAULT '',
    node_id                 TEXT NOT NULL DEFAULT '',
    origin                  TEXT NOT NULL DEFAULT '',
    org_id                  TEXT NOT NULL DEFAULT '',
    work_action             TEXT NOT NULL DEFAULT '',
    units_json              TEXT NOT NULL DEFAULT '',
    receipt_manifest_sha256 TEXT NOT NULL DEFAULT '',
    receipt_signed          INTEGER NOT NULL DEFAULT 0,
    flow_run_id             TEXT NOT NULL DEFAULT '',
    flow_node_id            TEXT NOT NULL DEFAULT '',
    delegated_node_id       TEXT NOT NULL DEFAULT '',
    node_uid                TEXT NOT NULL DEFAULT '',
    receipt_ids             TEXT NOT NULL DEFAULT '',
    receipts_json           TEXT NOT NULL DEFAULT '',
    receipts_truncated      INTEGER NOT NULL DEFAULT 0,
    caller_stable_id        TEXT NOT NULL DEFAULT '',
    caller_owner_id         TEXT NOT NULL DEFAULT '',
    synced                  INTEGER NOT NULL DEFAULT 0,
    created_at              TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE INDEX IF NOT EXISTS idx_job_usage_synced ON job_usage(synced) WHERE synced = 0;
`

// v2Columns are the columns added in schema v2, applied via ADD COLUMN to an
// existing v1 DB. Each is nullable-or-defaulted so old rows read cleanly.
var v2Columns = []struct{ name, ddl string }{
	{"origin", "ALTER TABLE job_usage ADD COLUMN origin TEXT NOT NULL DEFAULT ''"},
	{"org_id", "ALTER TABLE job_usage ADD COLUMN org_id TEXT NOT NULL DEFAULT ''"},
	{"work_action", "ALTER TABLE job_usage ADD COLUMN work_action TEXT NOT NULL DEFAULT ''"},
	{"units_json", "ALTER TABLE job_usage ADD COLUMN units_json TEXT NOT NULL DEFAULT ''"},
	{"receipt_manifest_sha256", "ALTER TABLE job_usage ADD COLUMN receipt_manifest_sha256 TEXT NOT NULL DEFAULT ''"},
	{"receipt_signed", "ALTER TABLE job_usage ADD COLUMN receipt_signed INTEGER NOT NULL DEFAULT 0"},
}

// v3Columns are the flow-attribution columns added in schema v3 (citadel-cli#1287),
// applied via ADD COLUMN to an existing v1/v2 DB. All NOT NULL DEFAULT ” so both
// old rows and an older binary reopening the DB read and write cleanly.
var v3Columns = []struct{ name, ddl string }{
	{"flow_run_id", "ALTER TABLE job_usage ADD COLUMN flow_run_id TEXT NOT NULL DEFAULT ''"},
	{"flow_node_id", "ALTER TABLE job_usage ADD COLUMN flow_node_id TEXT NOT NULL DEFAULT ''"},
	{"delegated_node_id", "ALTER TABLE job_usage ADD COLUMN delegated_node_id TEXT NOT NULL DEFAULT ''"},
	{"node_uid", "ALTER TABLE job_usage ADD COLUMN node_uid TEXT NOT NULL DEFAULT ''"},
	{"receipt_ids", "ALTER TABLE job_usage ADD COLUMN receipt_ids TEXT NOT NULL DEFAULT ''"},
}

// v4Columns are the signed work-receipt-body columns added in schema v4
// (aceteam#11146 / citadel-cli#1291), applied via ADD COLUMN to an existing
// v1/v2/v3 DB. Both NOT NULL DEFAULT so old rows and an older binary reopening the
// DB read and write cleanly.
var v4Columns = []struct{ name, ddl string }{
	{"receipts_json", "ALTER TABLE job_usage ADD COLUMN receipts_json TEXT NOT NULL DEFAULT ''"},
	{"receipts_truncated", "ALTER TABLE job_usage ADD COLUMN receipts_truncated INTEGER NOT NULL DEFAULT 0"},
}

// v5Columns are the verified-caller columns added in schema v5: the stable device
// id and owner id of the mesh peer a served call was made for. Both NOT NULL
// DEFAULT ” so old rows and an older binary reopening the DB stay readable.
var v5Columns = []struct{ name, ddl string }{
	{"caller_stable_id", "ALTER TABLE job_usage ADD COLUMN caller_stable_id TEXT NOT NULL DEFAULT ''"},
	{"caller_owner_id", "ALTER TABLE job_usage ADD COLUMN caller_owner_id TEXT NOT NULL DEFAULT ''"},
}

// synced states. QueryUnsynced reads only syncedNo, so a held reservation is
// never published until Finalize (or ReleaseHeld) moves it to syncedNo.
const (
	syncedNo   = 0
	syncedYes  = 1
	syncedHeld = 2
)

// Store provides SQLite-backed storage for usage records.
type Store struct {
	db *sql.DB
	// journalMode is the mode the database came back in ("wal" normally).
	journalMode string
}

// JournalMode reports the journal mode the store opened in. "wal" is the normal
// case; anything else means the filesystem refused WAL (a network or read-only
// filesystem) and the store runs in that mode.
func (s *Store) JournalMode() string { return s.journalMode }

// warnf receives the one warning OpenStore can emit. A variable so a test can
// observe it.
var warnf = log.Printf

// journalModeReader and journalRetrySleep are the seams for the bounded WAL
// retry (readJournalModeWith) and the open wiring.
var (
	readJournalModeFn = readJournalMode
	journalRetrySleep = time.Sleep
	journalRetryLimit = 5
)

// OpenStore opens (or creates) the usage database at dbPath and runs migrations.
func OpenStore(dbPath string) (*Store, error) {
	// Connection-level pragmas MUST ride in the DSN: database/sql pools
	// connections, and a PRAGMA run with db.Exec only configures whichever
	// connection happened to serve it. busy_timeout in particular has to be on
	// every connection, or two overlapping writers make the second one fail
	// immediately with SQLITE_BUSY instead of waiting for the lock. `citadel work`
	// holds this DB open (WAL) while a separate `citadel rag index` or `citadel
	// serve` process writes to it, and every served mesh call now writes a record
	// from its own request goroutine. journal_mode=WAL is a
	// property of the database file but is set per connection here too, so a fresh
	// pooled connection never reopens in rollback-journal mode.
	db, err := sql.Open("sqlite", dbPath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, fmt.Errorf("open usage db: %w", err)
	}

	// One connection: every writer in this process queues in Go instead of racing
	// for SQLite's single write lock, so concurrent served calls cannot fail each
	// other with SQLITE_BUSY. busy_timeout (above) still covers other processes.
	// Nothing here holds a result set open while issuing another statement.
	db.SetMaxOpenConns(1)

	// Fail now if the file cannot be opened or its journal mode cannot be read.
	mode, err := readJournalModeFn(db)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("enable WAL: %w", err)
	}
	// A filesystem that cannot do WAL (a network home, a read-only mount) answers
	// with another mode. That is not a reason to lose usage tracking, and with it
	// mesh chat, which refuses calls it cannot record: the store still works in
	// rollback mode, the single connection serialises this process's writers, and
	// busy_timeout covers other processes. So warn and continue. Whether a call can
	// be served depends on the store working, not on the journal mode.
	if warn := journalModeWarning(mode); warn != "" {
		warnf("usage: %s", warn)
	}

	// Create the table at the current version (no-op if it already exists), then
	// upgrade an older DB to the current schema version.
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	if err := migrateSchema(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}

	return &Store{db: db, journalMode: strings.ToLower(mode)}, nil
}

// readJournalMode reads the journal mode, which also opens the first connection
// and so applies the DSN's WAL request. Switching a database from the rollback
// journal to WAL needs a moment of exclusive access, and SQLite can answer a
// second process doing the same with "database is locked" without waiting, so a
// start that races another one retries a few times.
func readJournalMode(db *sql.DB) (string, error) {
	return retryJournalMode(func() (string, error) {
		var mode string
		err := db.QueryRow("PRAGMA journal_mode").Scan(&mode)
		return mode, err
	})
}

// retryJournalMode runs query up to journalRetryLimit times, pausing a little
// longer each time, and only while the failure is a lock/busy answer. Any other
// error, and the last lock error, is returned as is: the retry is bounded.
func retryJournalMode(query func() (string, error)) (string, error) {
	var (
		mode string
		err  error
	)
	for attempt := 0; attempt < journalRetryLimit; attempt++ {
		if mode, err = query(); err == nil {
			return mode, nil
		}
		msg := strings.ToLower(err.Error())
		if !strings.Contains(msg, "locked") && !strings.Contains(msg, "busy") {
			break
		}
		if attempt < journalRetryLimit-1 {
			journalRetrySleep(time.Duration(attempt+1) * 100 * time.Millisecond)
		}
	}
	return "", err
}

// journalModeWarning is empty for WAL and otherwise the line to log. The WAL
// pragma in the DSN is a request, not a guarantee (a read-only or networked
// filesystem answers with another mode); the store carries on in that mode.
func journalModeWarning(mode string) string {
	if strings.EqualFold(mode, "wal") {
		return ""
	}
	return fmt.Sprintf("the usage database is in %q journal mode, not wal (the filesystem may not support it); usage tracking continues in that mode, with less concurrency between processes", mode)
}

// afterColumnCheck is a test seam: it runs after migrateSchema has read the
// existing columns and before it adds any, the window in which a second process
// can add the same column.
var afterColumnCheck func()

// isDuplicateColumn reports the error SQLite returns for an ADD COLUMN of a
// column another opener has already added.
func isDuplicateColumn(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "duplicate column name")
}

// migrateSchema brings an existing job_usage table up to schemaVersion. It is
// idempotent: a fresh DB (created from `schema` above, already current) only has
// its user_version stamped; a v1 DB gets each missing v2 column added. Columns
// are checked against PRAGMA table_info first because SQLite errors on a
// duplicate ADD COLUMN (and older SQLite lacks ADD COLUMN IF NOT EXISTS).
func migrateSchema(db *sql.DB) error {
	var userVersion int
	if err := db.QueryRow("PRAGMA user_version").Scan(&userVersion); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if userVersion >= schemaVersion {
		return nil
	}

	existing, err := tableColumns(db, "job_usage")
	if err != nil {
		return err
	}
	// Each added column is check-then-ADD against table_info (SQLite errors on a
	// duplicate ADD COLUMN and older SQLite lacks ADD COLUMN IF NOT EXISTS), so a
	// v1->v5 / v2->v5 / v3->v5 upgrade applies only the columns actually missing.
	if afterColumnCheck != nil {
		afterColumnCheck()
	}
	var toAdd []struct{ name, ddl string }
	toAdd = append(toAdd, v2Columns...)
	toAdd = append(toAdd, v3Columns...)
	toAdd = append(toAdd, v4Columns...)
	toAdd = append(toAdd, v5Columns...)
	for _, col := range toAdd {
		if _, ok := existing[col.name]; ok {
			continue
		}
		// `citadel work` and `citadel serve` can open an old database at the same
		// time. The column check above is not atomic with the ADD, so a racing
		// opener that got there first is not a failure: the column exists, which
		// is what this step wanted.
		if _, err := db.Exec(col.ddl); err != nil && !isDuplicateColumn(err) {
			return fmt.Errorf("add column %s: %w", col.name, err)
		}
	}

	// PRAGMA user_version does not accept a bind parameter.
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", schemaVersion)); err != nil {
		return fmt.Errorf("set user_version: %w", err)
	}
	return nil
}

// tableColumns returns the set of column names on table.
func tableColumns(db *sql.DB, table string) (map[string]struct{}, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, fmt.Errorf("read table_info: %w", err)
	}
	defer rows.Close()
	cols := make(map[string]struct{})
	for rows.Next() {
		var (
			cid        int
			name       string
			ctype      string
			notNull    int
			dfltValue  sql.NullString
			primaryKey int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dfltValue, &primaryKey); err != nil {
			return nil, fmt.Errorf("scan table_info: %w", err)
		}
		cols[name] = struct{}{}
	}
	return cols, rows.Err()
}

// Insert stores a usage record. Duplicate job_id inserts are silently ignored
// (INSERT OR IGNORE on the unique job_id) — the dedup that makes outbox replay
// exactly-once at the ledger.
func (s *Store) Insert(r UsageRecord) error {
	_, err := s.insertRow(r, syncedNo, true)
	return err
}

// Reserve stores r as a HELD record and returns its row id. A held record is
// durable but invisible to QueryUnsynced, so the syncer never publishes a
// half-finished call. It exists for work whose outcome is only known after it
// ran (a served mesh call): writing the reservation BEFORE the work starts is
// what lets the caller refuse to start when the store cannot take the write.
// Finalize turns the reservation into a normal unsynced record; ReleaseHeld
// does the same for reservations a crashed process left behind. A duplicate
// job_id is an error, never a silent drop.
func (s *Store) Reserve(r UsageRecord) (int64, error) {
	return s.insertRow(r, syncedHeld, false)
}

// Finalize replaces a held reservation's mutable outcome fields with r's and
// releases it to the outbox. It fails (and changes nothing) when id is not a
// held reservation, so a record cannot be finalized twice.
func (s *Store) Finalize(id int64, r UsageRecord) error {
	res, err := s.db.Exec(`
		UPDATE job_usage SET
			backend = ?, model = ?, status = ?,
			started_at = ?, completed_at = ?, duration_ms = ?,
			prompt_tokens = ?, completion_tokens = ?, total_tokens = ?,
			request_bytes = ?, response_bytes = ?, error_message = ?,
			units_json = ?, synced = ?
		WHERE id = ? AND synced = ?`,
		r.Backend, r.Model, r.Status,
		r.StartedAt.UTC().Format(time.RFC3339), r.CompletedAt.UTC().Format(time.RFC3339), r.DurationMs,
		r.PromptTokens, r.CompletionTokens, r.TotalTokens,
		r.RequestBytes, r.ResponseBytes, r.ErrorMessage,
		marshalUnitsOrEmpty(r.Units), syncedNo,
		id, syncedHeld)
	if err != nil {
		return fmt.Errorf("finalize usage record: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("finalize usage record: id %d is not a held reservation", id)
	}
	return nil
}

// ReleaseHeldBefore releases held reservations that started before cutoff to the
// outbox as failed, interrupted calls, stamping completedAt. A reservation that
// is still held long after any call could still be running means the process
// that owned it died, or its Finalize failed; the call may have been served, so
// the platform must still see it (with unknown tokens) rather than lose it. The
// cutoff keeps a reservation another live process (a concurrent `citadel serve`)
// is still serving from being released under it. Returns the number released.
func (s *Store) ReleaseHeldBefore(cutoff, completedAt time.Time) (int, error) {
	res, err := s.db.Exec(`
		UPDATE job_usage SET
			status = 'failed', error_message = 'interrupted', completed_at = ?, synced = ?
		WHERE synced = ? AND started_at < ?`,
		completedAt.UTC().Format(time.RFC3339), syncedNo, syncedHeld, cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, fmt.Errorf("release held usage records: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// PruneSyncedBefore deletes synced records that completed before cutoff. Only
// synced rows are eligible: an unsynced row is still in the outbox and a held
// reservation may belong to a call a live handler is still serving. A row with
// no completed_at is kept because it has no age to compare. Returns the number
// of rows deleted.
func (s *Store) PruneSyncedBefore(ctx context.Context, cutoff time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM job_usage
		WHERE synced = ? AND completed_at != '' AND completed_at < ?`,
		syncedYes, cutoff.UTC().Format(time.RFC3339))
	if err != nil {
		return 0, fmt.Errorf("prune synced usage records: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func marshalUnitsOrEmpty(units map[string]int64) string {
	if len(units) == 0 {
		return ""
	}
	b, err := json.Marshal(units)
	if err != nil {
		return ""
	}
	return string(b)
}

func (s *Store) insertRow(r UsageRecord, synced int, orIgnore bool) (int64, error) {
	unitsJSON := ""
	if len(r.Units) > 0 {
		b, err := json.Marshal(r.Units)
		if err != nil {
			return 0, fmt.Errorf("marshal units: %w", err)
		}
		unitsJSON = string(b)
	}
	receiptIDsJSON := ""
	if len(r.ReceiptIDs) > 0 {
		b, err := json.Marshal(r.ReceiptIDs)
		if err != nil {
			return 0, fmt.Errorf("marshal receipt_ids: %w", err)
		}
		receiptIDsJSON = string(b)
	}
	receiptsJSON := ""
	if len(r.Receipts) > 0 {
		b, err := json.Marshal(r.Receipts)
		if err != nil {
			return 0, fmt.Errorf("marshal receipts: %w", err)
		}
		receiptsJSON = string(b)
	}
	verb := "INSERT"
	if orIgnore {
		verb = "INSERT OR IGNORE"
	}
	res, err := s.db.Exec(verb+` INTO job_usage (
			job_id, job_type, backend, model, status,
			started_at, completed_at, duration_ms,
			prompt_tokens, completion_tokens, total_tokens,
			request_bytes, response_bytes,
			error_message, node_id,
			origin, org_id, work_action, units_json,
			receipt_manifest_sha256, receipt_signed,
			flow_run_id, flow_node_id, delegated_node_id, node_uid, receipt_ids,
			receipts_json, receipts_truncated,
			caller_stable_id, caller_owner_id, synced
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.JobID, r.JobType, r.Backend, r.Model, r.Status,
		r.StartedAt.UTC().Format(time.RFC3339), r.CompletedAt.UTC().Format(time.RFC3339), r.DurationMs,
		r.PromptTokens, r.CompletionTokens, r.TotalTokens,
		r.RequestBytes, r.ResponseBytes,
		r.ErrorMessage, r.NodeID,
		r.Origin, r.OrgID, r.WorkAction, unitsJSON,
		r.ReceiptManifestSHA256, boolToInt(r.ReceiptSigned),
		r.FlowRunID, r.FlowNodeID, r.DelegatedNodeID, r.NodeUID, receiptIDsJSON,
		receiptsJSON, r.ReceiptsTruncated,
		r.CallerStableID, r.CallerOwnerID, synced,
	)
	if err != nil {
		return 0, fmt.Errorf("insert usage record: %w", err)
	}
	id, _ := res.LastInsertId()
	return id, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// QueryUnsynced returns up to limit records that have not been synced.
func (s *Store) QueryUnsynced(limit int) ([]UsageRecord, error) {
	rows, err := s.db.Query(`
		SELECT id, job_id, job_type, backend, model, status,
		       started_at, completed_at, duration_ms,
		       prompt_tokens, completion_tokens, total_tokens,
		       request_bytes, response_bytes,
		       error_message, node_id,
		       origin, org_id, work_action, units_json,
		       receipt_manifest_sha256, receipt_signed,
		       flow_run_id, flow_node_id, delegated_node_id, node_uid, receipt_ids,
		       receipts_json, receipts_truncated,
		       caller_stable_id, caller_owner_id
		FROM job_usage
		WHERE synced = 0
		ORDER BY id ASC
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("query unsynced: %w", err)
	}
	defer rows.Close()

	var records []UsageRecord
	for rows.Next() {
		var r UsageRecord
		var startedAt, completedAt, unitsJSON, receiptIDsJSON, receiptsJSON string
		var receiptSigned int
		if err := rows.Scan(
			&r.ID, &r.JobID, &r.JobType, &r.Backend, &r.Model, &r.Status,
			&startedAt, &completedAt, &r.DurationMs,
			&r.PromptTokens, &r.CompletionTokens, &r.TotalTokens,
			&r.RequestBytes, &r.ResponseBytes,
			&r.ErrorMessage, &r.NodeID,
			&r.Origin, &r.OrgID, &r.WorkAction, &unitsJSON,
			&r.ReceiptManifestSHA256, &receiptSigned,
			&r.FlowRunID, &r.FlowNodeID, &r.DelegatedNodeID, &r.NodeUID, &receiptIDsJSON,
			&receiptsJSON, &r.ReceiptsTruncated,
			&r.CallerStableID, &r.CallerOwnerID,
		); err != nil {
			return nil, fmt.Errorf("scan row: %w", err)
		}
		if t, err := time.Parse(time.RFC3339, startedAt); err == nil {
			r.StartedAt = t
		}
		if t, err := time.Parse(time.RFC3339, completedAt); err == nil {
			r.CompletedAt = t
		}
		r.ReceiptSigned = receiptSigned != 0
		if unitsJSON != "" {
			var units map[string]int64
			if err := json.Unmarshal([]byte(unitsJSON), &units); err == nil {
				r.Units = units
			}
		}
		if receiptIDsJSON != "" {
			var ids []string
			if err := json.Unmarshal([]byte(receiptIDsJSON), &ids); err == nil {
				r.ReceiptIDs = ids
			}
		}
		if receiptsJSON != "" {
			var receipts []map[string]any
			if err := json.Unmarshal([]byte(receiptsJSON), &receipts); err == nil {
				r.Receipts = receipts
			}
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// MarkSynced sets the synced flag to 1 for the given record IDs.
func (s *Store) MarkSynced(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare("UPDATE job_usage SET synced = 1 WHERE id = ? AND synced = 0")
	if err != nil {
		return fmt.Errorf("prepare update: %w", err)
	}
	defer stmt.Close()

	for _, id := range ids {
		if _, err := stmt.Exec(id); err != nil {
			return fmt.Errorf("mark synced id=%d: %w", id, err)
		}
	}

	return tx.Commit()
}

// Close closes the database connection.
func (s *Store) Close() error {
	return s.db.Close()
}
