// Package nodeindex provides a node-local semantic index over the files a
// Citadel node hosts. It is the node tier of the two-tier (central + node-local)
// index described in aceteam#6087: the drive indexes what's on the drive, the
// node indexes what's on the node, and search fans out across both.
//
// Storage is a pure-Go SQLite database (modernc.org/sqlite, the same engine the
// usage store uses) at, by default, ~/citadel-node/index.db. Embeddings are
// stored as little-endian float32 BLOBs and KNN is a brute-force cosine scan in
// Go.
//
// Why not sqlite-vec: sqlite-vec is a C loadable extension. Release builds are
// CGO_ENABLED=0 (see build.sh) and the SQLite driver is the cgo-free modernc
// engine, which cannot load C extensions. Instead, hnsw.go adds a pure-Go HNSW
// (coder/hnsw) query accelerator that builds an in-memory ANN index from these
// same SQLite rows — keeping CGO_ENABLED=0 intact — while SQLite stays the
// durable source of truth. Search prefers the accelerator and falls back to the
// brute-force cosine scan when it is empty, disabled, or dimension-mismatched
// (aceteam#6087; citadel-cli#617-619).
package nodeindex

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"time"

	_ "modernc.org/sqlite"
)

// schema is the node-local index schema. This SQLite database is a node-local
// cache, NOT the central (sacred) DB; it may be recreated at any time by
// re-running FILE_INDEX.
const schema = `
CREATE TABLE IF NOT EXISTS indexed_files (
    path          TEXT PRIMARY KEY,
    content_hash  TEXT NOT NULL,
    mtime         INTEGER NOT NULL DEFAULT 0,
    size          INTEGER NOT NULL DEFAULT 0,
    model         TEXT NOT NULL DEFAULT '',
    dim           INTEGER NOT NULL DEFAULT 0,
    chunk_count   INTEGER NOT NULL DEFAULT 0,
    indexed_at    TEXT NOT NULL DEFAULT (datetime('now'))
);
CREATE TABLE IF NOT EXISTS chunks (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    path         TEXT NOT NULL,
    chunk_index  INTEGER NOT NULL,
    text         TEXT NOT NULL,
    embedding    BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_chunks_path ON chunks(path);
CREATE TABLE IF NOT EXISTS document_outcomes (
    path          TEXT PRIMARY KEY,
    content_hash  TEXT NOT NULL,
    outcome       TEXT NOT NULL,
    recorded_at   TEXT NOT NULL
);
`

// Store is a node-local semantic index backed by SQLite. A pure-Go HNSW query
// accelerator (see hnsw.go) sits in front of the brute-force cosine scan when
// enabled; SQLite remains the durable source of truth.
type Store struct {
	db     *sql.DB
	dbPath string
	// accel is the process-global HNSW accelerator for dbPath, or nil when the
	// accelerator is disabled via CITADEL_INDEX_HNSW. Shared across every Store
	// opened against the same index so a long-running process builds it once.
	accel *accelerator
	// beforeCommit is a nil-by-default deterministic test seam. Production
	// cannot configure it and it performs no I/O when unset.
	beforeCommit func()
}

// Chunk is one embedded unit of a file: a slice of text and its vector.
type Chunk struct {
	Index     int
	Text      string
	Embedding []float32
}

// SearchHit is one KNN result: the source file, which chunk, the chunk text,
// and the cosine similarity score in [-1, 1].
type SearchHit struct {
	Path       string  `json:"path"`
	ChunkIndex int     `json:"chunk_index"`
	Text       string  `json:"text"`
	Score      float64 `json:"score"`
}

// Open opens (or creates) the node-local index database at dbPath and runs
// migrations. WAL mode lets a FILE_SEMANTIC_SEARCH read proceed while a
// FILE_INDEX write is in flight.
func Open(dbPath string) (*Store, error) {
	if dbPath == "" {
		return nil, fmt.Errorf("index db path is empty")
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open index db: %w", err)
	}
	if _, err := db.Exec("PRAGMA busy_timeout=5000"); err != nil {
		db.Close()
		return nil, fmt.Errorf("set busy_timeout: %w", err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		db.Close()
		return nil, fmt.Errorf("enable WAL: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}
	// Databases created before extraction was recorded lack the column.
	if err := ensureExtractionColumn(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("run migrations: %w", err)
	}
	s := &Store{db: db, dbPath: dbPath}
	if !accelDisabled() {
		s.accel = getAccelerator(dbPath)
	}
	return s, nil
}

// ensureExtractionColumn adds indexed_files.extraction to an index created
// before it existed. The empty value means "not recorded". Several processes
// (a worker, a search, the CLI) may open a legacy index at the same moment, so
// a failed ALTER is not an error when the column is there afterwards.
func ensureExtractionColumn(db *sql.DB) error {
	has, err := hasExtractionColumn(db)
	if err != nil || has {
		return err
	}
	if _, aerr := db.Exec(`ALTER TABLE indexed_files ADD COLUMN extraction TEXT NOT NULL DEFAULT ''`); aerr != nil {
		if has, err := hasExtractionColumn(db); err == nil && has {
			return nil // another opener added it first
		}
		return aerr
	}
	return nil
}

func hasExtractionColumn(db *sql.DB) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(indexed_files)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == "extraction" {
			return true, nil
		}
	}
	return false, rows.Err()
}

// Close releases the underlying database handle.
func (s *Store) Close() error {
	return s.db.Close()
}

// FileHash returns the content hash recorded for path and whether the path is
// currently indexed. It lets FILE_INDEX skip files whose content is unchanged.
func (s *Store) FileHash(path string) (hash string, indexed bool, err error) {
	return s.FileHashContext(context.Background(), path)
}

// FileHashContext is FileHash with caller-owned cancellation.
func (s *Store) FileHashContext(ctx context.Context, path string) (hash string, indexed bool, err error) {
	row := s.db.QueryRowContext(ctx, `SELECT content_hash FROM indexed_files WHERE path = ?`, path)
	switch err := row.Scan(&hash); err {
	case nil:
		return hash, true, nil
	case sql.ErrNoRows:
		return "", false, nil
	default:
		return "", false, fmt.Errorf("query file hash: %w", err)
	}
}

// FileExtraction returns how the indexed text of path was obtained ("" when the
// file is not indexed or the method was not recorded).
func (s *Store) FileExtraction(ctx context.Context, path string) (string, error) {
	var m string
	err := s.db.QueryRowContext(ctx, `SELECT extraction FROM indexed_files WHERE path = ?`, path).Scan(&m)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("query file extraction: %w", err)
	}
	return m, nil
}

// Remembered document outcomes (see SetDocumentOutcomeContext).
const (
	OutcomeFailed = "failed"
	OutcomeNoText = "no_text"
)

// SetDocumentOutcomeContext remembers that the document at path, with the given
// content hash, produced no index rows: it failed to parse within its bounds
// ("failed") or holds no text ("no_text"). An unchanged file is then not parsed
// again on every run; a changed one has a different hash and is retried.
func (s *Store) SetDocumentOutcomeContext(ctx context.Context, path, contentHash, outcome string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO document_outcomes (path, content_hash, outcome, recorded_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET content_hash=excluded.content_hash, outcome=excluded.outcome, recorded_at=excluded.recorded_at`,
		path, contentHash, outcome, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("record document outcome: %w", err)
	}
	return nil
}

// DocumentOutcomeContext returns the remembered outcome for path when it was
// recorded for exactly contentHash. A "failed" outcome older than failedMaxAge
// (when positive) no longer counts, so a file that failed for a reason outside
// its bytes is retried eventually.
func (s *Store) DocumentOutcomeContext(ctx context.Context, path, contentHash string, failedMaxAge time.Duration) (outcome string, ok bool, err error) {
	var h, at string
	err = s.db.QueryRowContext(ctx, `SELECT content_hash, outcome, recorded_at FROM document_outcomes WHERE path = ?`, path).Scan(&h, &outcome, &at)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("query document outcome: %w", err)
	}
	if h != contentHash {
		return outcome, false, nil
	}
	if outcome == OutcomeFailed && failedMaxAge > 0 {
		if t, perr := time.Parse(time.RFC3339, at); perr != nil || time.Since(t) > failedMaxAge {
			return outcome, false, nil
		}
	}
	return outcome, true, nil
}

// PruneDocumentOutcomesContext deletes remembered outcomes for which keep
// returns false (for example paths that no longer exist), without touching
// indexed files.
func (s *Store) PruneDocumentOutcomesContext(ctx context.Context, keep func(path string) bool) error {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM document_outcomes`)
	if err != nil {
		return fmt.Errorf("list document outcomes: %w", err)
	}
	var drop []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return err
		}
		if !keep(p) {
			drop = append(drop, p)
		}
	}
	rows.Close()
	for _, p := range drop {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM document_outcomes WHERE path = ?`, p); err != nil {
			return fmt.Errorf("prune document outcome: %w", err)
		}
	}
	return rows.Err()
}

// IndexedPaths returns the set of currently indexed file paths, so a re-index of
// a directory can prune entries whose files were deleted on disk.
func (s *Store) IndexedPaths() (map[string]struct{}, error) {
	return s.IndexedPathsContext(context.Background())
}

// IndexedPathsContext is IndexedPaths with caller-owned cancellation.
func (s *Store) IndexedPathsContext(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM indexed_files`)
	if err != nil {
		return nil, fmt.Errorf("query indexed paths: %w", err)
	}
	defer rows.Close()
	out := make(map[string]struct{})
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan path: %w", err)
		}
		out[p] = struct{}{}
	}
	return out, rows.Err()
}

// UpsertFile replaces the indexed representation of a single file: it deletes any
// prior chunks for path and inserts the file row plus its chunks in one
// transaction, so a re-index never leaves duplicate or orphaned chunks.
func (s *Store) UpsertFile(path, contentHash string, mtime, size int64, model string, dim int, chunks []Chunk) error {
	return s.UpsertFileContext(context.Background(), path, contentHash, mtime, size, model, dim, chunks)
}

// UpsertFileContext is UpsertFile with cancellation bound to every SQL
// operation and the transaction lifetime.
func (s *Store) UpsertFileContext(ctx context.Context, path, contentHash string, mtime, size int64, model string, dim int, chunks []Chunk) error {
	return s.UpsertFileExtractedContext(ctx, path, contentHash, mtime, size, model, dim, "", chunks)
}

// UpsertFileExtractedContext is UpsertFileContext that also records how the
// file's text was obtained (for example "text" or "pdf_text_layer"), so the
// index can say where a chunk came from. An empty extraction means unrecorded.
func (s *Store) UpsertFileExtractedContext(ctx context.Context, path, contentHash string, mtime, size int64, model string, dim int, extraction string, chunks []Chunk) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit

	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE path = ?`, path); err != nil {
		return fmt.Errorf("delete old chunks: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM document_outcomes WHERE path = ?`, path); err != nil {
		return fmt.Errorf("clear document outcome: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO indexed_files (path, content_hash, mtime, size, model, dim, chunk_count, indexed_at, extraction)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			content_hash=excluded.content_hash,
			mtime=excluded.mtime,
			size=excluded.size,
			model=excluded.model,
			dim=excluded.dim,
			chunk_count=excluded.chunk_count,
			indexed_at=excluded.indexed_at,
			extraction=excluded.extraction`,
		path, contentHash, mtime, size, model, dim, len(chunks),
		time.Now().UTC().Format(time.RFC3339), extraction); err != nil {
		return fmt.Errorf("upsert file row: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO chunks (path, chunk_index, text, embedding) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare chunk insert: %w", err)
	}
	defer stmt.Close()
	for _, c := range chunks {
		if _, err := stmt.ExecContext(ctx, path, c.Index, c.Text, encodeVector(c.Embedding)); err != nil {
			return fmt.Errorf("insert chunk %d: %w", c.Index, err)
		}
	}
	if s.beforeCommit != nil {
		s.beforeCommit()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// DeleteFile removes a file and its chunks from the index (used when a file that
// was previously indexed no longer exists on disk).
func (s *Store) DeleteFile(path string) error {
	return s.DeleteFileContext(context.Background(), path)
}

// DeleteFileContext is DeleteFile with cancellation bound to every SQL
// operation and the transaction lifetime.
func (s *Store) DeleteFileContext(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE path = ?`, path); err != nil {
		return fmt.Errorf("delete chunks: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM indexed_files WHERE path = ?`, path); err != nil {
		return fmt.Errorf("delete file row: %w", err)
	}
	if s.beforeCommit != nil {
		s.beforeCommit()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// Search returns the topK highest-scoring chunks for the query vector, best
// first, by cosine similarity. When the HNSW accelerator is enabled and built it
// serves the query as an approximate-nearest-neighbor descent (with exact cosine
// scores recomputed from the returned vectors); otherwise it falls back to the
// brute-force cosine scan. A query vector with zero magnitude, or an empty
// index, yields no hits.
func (s *Store) Search(query []float32, topK int) ([]SearchHit, error) {
	return s.search(query, topK, nil)
}

// SearchFiltered is Search restricted to chunks whose source file path satisfies
// keep. It is the path-prefix filter behind FILE_SEMANTIC_SEARCH's path_prefixes
// (aceteam#10876 C2): a non-nil keep is applied to each candidate row BEFORE it is
// scored and before the top-K trim, so the returned K are exactly the K
// best-scoring rows that pass the filter — never an under-filled top-K produced
// by post-filtering a pre-trimmed result. When keep is non-nil the HNSW
// accelerator is bypassed (it returns exactly topK unfilterable candidates, so
// post-filtering it would under-fill); the brute-force scan is exact and its
// per-row work is strictly cheaper when a row is filtered out before scoring. A
// nil keep is identical to Search.
func (s *Store) SearchFiltered(query []float32, topK int, keep func(path string) bool) ([]SearchHit, error) {
	return s.search(query, topK, keep)
}

// search is the shared implementation behind Search/SearchFiltered. With a nil
// keep it prefers the HNSW accelerator; with a non-nil keep it always uses the
// exact brute-force scan so the filter is applied before the top-K trim.
func (s *Store) search(query []float32, topK int, keep func(path string) bool) ([]SearchHit, error) {
	if topK <= 0 {
		topK = 10
	}
	qNorm := norm(query)
	if qNorm == 0 {
		return nil, nil
	}
	if keep == nil && s.accel != nil {
		hits, served, err := s.accel.search(s.db, query, qNorm, topK)
		if err != nil {
			return nil, err
		}
		if served {
			return hits, nil
		}
	}
	return s.searchBruteFiltered(query, qNorm, topK, keep)
}

// searchBrute is the brute-force cosine KNN over every stored chunk. It is the
// fallback path (empty/unbuilt accelerator, disabled accelerator, or a
// dimension-mismatched query) and the parity reference the accelerator is tested
// against.
func (s *Store) searchBrute(query []float32, qNorm float64, topK int) ([]SearchHit, error) {
	return s.searchBruteFiltered(query, qNorm, topK, nil)
}

// searchBruteFiltered is searchBrute with an optional per-row path filter applied
// before scoring. keep == nil scores every chunk (the plain brute-force scan).
func (s *Store) searchBruteFiltered(query []float32, qNorm float64, topK int, keep func(path string) bool) ([]SearchHit, error) {
	if topK <= 0 {
		topK = 10
	}
	rows, err := s.db.Query(`SELECT path, chunk_index, text, embedding FROM chunks`)
	if err != nil {
		return nil, fmt.Errorf("scan chunks: %w", err)
	}
	defer rows.Close()

	var hits []SearchHit
	for rows.Next() {
		var (
			path string
			idx  int
			text string
			blob []byte
		)
		if err := rows.Scan(&path, &idx, &text, &blob); err != nil {
			return nil, fmt.Errorf("scan chunk row: %w", err)
		}
		if keep != nil && !keep(path) {
			continue
		}
		vec := decodeVector(blob)
		score := cosinePrenorm(query, qNorm, vec)
		if math.IsNaN(score) {
			continue
		}
		hits = append(hits, SearchHit{Path: path, ChunkIndex: idx, Text: text, Score: score})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chunks: %w", err)
	}

	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > topK {
		hits = hits[:topK]
	}
	return hits, nil
}

// Stats reports how many files and chunks are indexed (used by tests and
// diagnostics).
func (s *Store) Stats() (files, chunks int, err error) {
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM indexed_files`).Scan(&files); err != nil {
		return 0, 0, fmt.Errorf("count files: %w", err)
	}
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM chunks`).Scan(&chunks); err != nil {
		return 0, 0, fmt.Errorf("count chunks: %w", err)
	}
	return files, chunks, nil
}

// Status is a human-facing summary of the node-local index: how much is indexed
// and with which model. Model, Dim, and LastIndexed are taken from the most
// recently indexed file so the caller can report accurate provenance; they are
// zero-valued for an empty index.
type Status struct {
	Files       int    `json:"files"`
	Chunks      int    `json:"chunks"`
	Model       string `json:"model"`
	Dim         int    `json:"dim"`
	LastIndexed string `json:"last_indexed"`
}

// Status returns the index summary (file/chunk counts plus the model, dim, and
// timestamp of the most recently indexed file).
func (s *Store) Status() (Status, error) {
	var st Status
	files, chunks, err := s.Stats()
	if err != nil {
		return Status{}, err
	}
	st.Files, st.Chunks = files, chunks

	// Model/dim/last-indexed come from the newest file row. On an empty index
	// there is no row, so leave the zero values.
	row := s.db.QueryRow(`SELECT model, dim, indexed_at FROM indexed_files ORDER BY indexed_at DESC LIMIT 1`)
	switch err := row.Scan(&st.Model, &st.Dim, &st.LastIndexed); err {
	case nil, sql.ErrNoRows:
		return st, nil
	default:
		return Status{}, fmt.Errorf("query index status: %w", err)
	}
}

// encodeVector serializes a float32 vector to a little-endian byte blob.
func encodeVector(v []float32) []byte {
	buf := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(f))
	}
	return buf
}

// decodeVector deserializes a little-endian byte blob into a float32 vector.
// Trailing bytes that do not form a full float32 are ignored.
func decodeVector(b []byte) []float32 {
	n := len(b) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

// norm returns the Euclidean length of v.
func norm(v []float32) float64 {
	var sum float64
	for _, f := range v {
		sum += float64(f) * float64(f)
	}
	return math.Sqrt(sum)
}

// cosinePrenorm computes cosine similarity between query (whose norm is
// precomputed as qNorm) and vec. Returns NaN when the vectors have mismatched
// lengths or vec has zero magnitude, so the caller can skip the hit.
func cosinePrenorm(query []float32, qNorm float64, vec []float32) float64 {
	if len(vec) != len(query) || qNorm == 0 {
		return math.NaN()
	}
	var dot, vSum float64
	for i := range query {
		dot += float64(query[i]) * float64(vec[i])
		vSum += float64(vec[i]) * float64(vec[i])
	}
	vNorm := math.Sqrt(vSum)
	if vNorm == 0 {
		return math.NaN()
	}
	return dot / (qNorm * vNorm)
}
