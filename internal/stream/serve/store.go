package serve

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	_ "modernc.org/sqlite"
)

// The schema lives here, not in a migration file: stream.db is node-local
// state that only this package reads and writes.
const storeSchema = `
CREATE TABLE IF NOT EXISTS checkpoints (
	stream_id TEXT PRIMARY KEY,
	definition_digest TEXT NOT NULL,
	pack_digest TEXT NOT NULL,
	clock_ns INTEGER NOT NULL,
	wall_ns INTEGER NOT NULL,
	sources TEXT NOT NULL,
	engine BLOB NOT NULL,
	updated_ns INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS alert_outbox (
	alert_id TEXT PRIMARY KEY,
	stream_id TEXT NOT NULL,
	definition_digest TEXT NOT NULL,
	record TEXT NOT NULL,
	created_ns INTEGER NOT NULL,
	synced INTEGER NOT NULL DEFAULT 0,
	synced_ns INTEGER
);
CREATE INDEX IF NOT EXISTS alert_outbox_unsynced ON alert_outbox (stream_id, synced, created_ns);
`

// Position is where a source resumes. For a file it is the byte offset just
// past the last line the engine evaluated, on a specific inode. Syslog
// sources have no replayable position and keep only their sequence number.
type Position struct {
	Path         string `json:"path,omitempty"`
	Inode        uint64 `json:"inode,omitempty,string"`
	Offset       int64  `json:"offset,omitempty,string"`
	PrefixBytes  int64  `json:"prefix_bytes,omitempty"`
	PrefixSHA256 string `json:"prefix_sha256,omitempty"`
	Seq          uint64 `json:"seq,string"`
}

// Checkpoint is one atomic stream state: positions, engine and clock agree.
type Checkpoint struct {
	StreamID         string
	DefinitionDigest string
	PackDigest       string
	ClockNS          int64
	WallNS           int64
	Sources          map[string]Position
	Engine           []byte
	UpdatedNS        int64
}

// OutboxAlert is one durable alert awaiting delivery.
type OutboxAlert struct {
	AlertID          string
	StreamID         string
	DefinitionDigest string
	Record           []byte
	CreatedNS        int64
}

// Store is stream.db. Commits use WAL with synchronous=FULL, so a returned
// Commit has been fsynced: the alert is durable on the node.
type Store struct {
	db *sql.DB
}

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)")
	if err != nil {
		return nil, fmt.Errorf("open stream store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(storeSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize stream store: %w", err)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Chmod(p, 0600); err != nil && !errors.Is(err, os.ErrNotExist) {
			db.Close()
			return nil, fmt.Errorf("restrict stream store: %w", err)
		}
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// LoadCheckpoint returns nil when the stream has never checkpointed.
func (s *Store) LoadCheckpoint(streamID string) (*Checkpoint, error) {
	cp := Checkpoint{StreamID: streamID}
	var sources string
	err := s.db.QueryRow(`SELECT definition_digest, pack_digest, clock_ns, wall_ns, sources, engine, updated_ns FROM checkpoints WHERE stream_id = ?`, streamID).
		Scan(&cp.DefinitionDigest, &cp.PackDigest, &cp.ClockNS, &cp.WallNS, &sources, &cp.Engine, &cp.UpdatedNS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read checkpoint: %w", err)
	}
	if err := json.Unmarshal([]byte(sources), &cp.Sources); err != nil {
		return nil, fmt.Errorf("decode checkpoint positions: %w", err)
	}
	return &cp, nil
}

// Commit writes alerts and the checkpoint that follows them in one
// transaction. An alert id already present is ignored, so a replay can never
// produce a second row for the same alert.
func (s *Store) Commit(cp Checkpoint, alerts []OutboxAlert) error {
	sources, err := json.Marshal(cp.Sources)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin stream commit: %w", err)
	}
	defer tx.Rollback()
	for _, a := range alerts {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO alert_outbox (alert_id, stream_id, definition_digest, record, created_ns) VALUES (?, ?, ?, ?, ?)`,
			a.AlertID, a.StreamID, a.DefinitionDigest, string(a.Record), a.CreatedNS); err != nil {
			return fmt.Errorf("write alert: %w", err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO checkpoints (stream_id, definition_digest, pack_digest, clock_ns, wall_ns, sources, engine, updated_ns)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(stream_id) DO UPDATE SET definition_digest = excluded.definition_digest, pack_digest = excluded.pack_digest,
		clock_ns = excluded.clock_ns, wall_ns = excluded.wall_ns, sources = excluded.sources, engine = excluded.engine, updated_ns = excluded.updated_ns`,
		cp.StreamID, cp.DefinitionDigest, cp.PackDigest, cp.ClockNS, cp.WallNS, string(sources), cp.Engine, cp.UpdatedNS); err != nil {
		return fmt.Errorf("write checkpoint: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit stream state: %w", err)
	}
	return nil
}

// OutboxDepth reports unsynced alerts and the age of the oldest one.
func (s *Store) OutboxDepth(streamID string, now time.Time) (int, time.Duration, error) {
	var n int
	var oldest sql.NullInt64
	if err := s.db.QueryRow(`SELECT COUNT(*), MIN(created_ns) FROM alert_outbox WHERE stream_id = ? AND synced = 0`, streamID).Scan(&n, &oldest); err != nil {
		return 0, 0, err
	}
	if !oldest.Valid {
		return n, 0, nil
	}
	return n, now.Sub(time.Unix(0, oldest.Int64)), nil
}

// Outbox lists every stored alert for a stream, oldest first.
func (s *Store) Outbox(streamID string) ([]OutboxAlert, error) {
	rows, err := s.db.Query(`SELECT alert_id, stream_id, definition_digest, record, created_ns FROM alert_outbox WHERE stream_id = ? ORDER BY created_ns, alert_id`, streamID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxAlert
	for rows.Next() {
		var a OutboxAlert
		var record string
		if err := rows.Scan(&a.AlertID, &a.StreamID, &a.DefinitionDigest, &record, &a.CreatedNS); err != nil {
			return nil, err
		}
		a.Record = []byte(record)
		out = append(out, a)
	}
	return out, rows.Err()
}
