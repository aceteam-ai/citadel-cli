// internal/jobs/file_index.go
package jobs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/aep"
	"github.com/aceteam-ai/citadel-cli/internal/doctext"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/nodeindex"
)

// defaultEmbeddingModel is the TEI model used when a FILE_INDEX /
// FILE_SEMANTIC_SEARCH job does not specify one. It must match the model the
// node's TEI service actually serves (see services/compose/tei.yml). Overridable
// per-job via the "model" payload field or globally via CITADEL_EMBEDDING_MODEL.
const defaultEmbeddingModel = "gte-multilingual-base"

// maxIndexFileBytes is the DEFAULT per-file read budget for FILE_INDEX. A file
// larger than the effective budget (resolveIndexMaxFileBytes: payload >
// CITADEL_INDEX_MAX_FILE_BYTES > this default) is stream-read up to the budget
// and its head indexed (reported as truncated), bounding memory without silently
// dropping the file (aceteam#10876 C2).
const maxIndexFileBytes = 1 << 20 // 1 MiB

// chunkTargetBytes is the approximate size of one embedded chunk. Chunking is
// paragraph-aware: paragraphs are accumulated until this budget is exceeded.
const chunkTargetBytes = 1000

// maxChunksPerFile bounds how many chunks a single file contributes, so a
// pathological file cannot dominate the index or the embedding batch.
const maxChunksPerFile = 200

// FileIndexHandler handles FILE_INDEX jobs. It walks a workspace path, computes
// each text file's content hash, and (re)embeds only files whose content changed
// since the last index, upserting their chunk vectors into the node-local index.
// Files previously indexed under the same root that no longer exist on disk are
// pruned.
//
// It is the node tier of aceteam#6087's two-tier index. Path validation and
// binary/noise-dir skipping mirror FileSearchHandler so the two stay consistent.
type FileIndexHandler struct {
	// WorkspaceDir is the sandbox root, used to validate the index path.
	WorkspaceDir string
	// DBPath is the node-local index database path. If empty, it is resolved
	// from CITADEL_INDEX_DB or a default beside the workspace.
	DBPath string
	// IndexesDir is the machine-convergent base dir (<node_config_dir>/indexes)
	// for per-org namespaced index DBs (aceteam#10876 C2). Resolved in the
	// cmd/worker layer (jobs.IndexesDirFor(network.GetNodeConfigDir())) and set
	// here — this leaf package never resolves it itself. Empty means a payload
	// `index` namespace cannot be served (fails closed); the default (no `index`)
	// path is unaffected.
	IndexesDir string
	// AllowOutsideWorkspace mirrors the read-handler relaxation flag.
	AllowOutsideWorkspace bool
	// AuthorizedRoots resolves the operator-bound authorized roots a dispatched
	// FILE_INDEX may read in addition to the workspace (aceteam#10876 C6); see
	// FileReadHandler.AuthorizedRoots. nil/empty means workspace-only. On the
	// local rag.Service path this stays nil (that path sets AllowOutsideWorkspace
	// and validates against the roots allowlist itself before dispatch).
	AuthorizedRoots func() []string
	// Signer signs the per-stage work receipt (aceteam#10876 C7). nil on the
	// local/zero-value path (rag.Service, tests) — no receipt is produced. The
	// worker construction site sets it alongside Dispatched=true.
	Signer aep.Signer
	// NodeID is the preferred receipt node_id (fabric id); empty falls back to the
	// signer's fingerprint.
	NodeID string
	// Dispatched marks this as fail-closed dispatched work: if a receipt cannot be
	// signed the job FAILS with ErrReceiptSigningUnavailable. Set only on the
	// worker path; the zero value (local/tests) never signs and never fails closed.
	Dispatched bool
	// Origin is the usage-record attribution (OriginDispatched / OriginLocalCLI).
	// Empty on the zero value.
	Origin string
	// nowFn is a test seam for the receipt issued_at; nil uses time.Now.
	nowFn func() time.Time
	// embeddingOp is an optional hermetic test seam. Production always creates
	// one fresh operation per Execute call below.
	embeddingOp *teiEmbeddingOperation
	// afterUpsert is a nil-by-default deterministic test seam invoked only after
	// a successful store commit and before the handler's hard-context check.
	afterUpsert func()
	// afterDelete is a nil-by-default deterministic test seam invoked only after
	// a successful prune deletion and before the next hard/soft boundary.
	afterDelete func()
}

// Capabilities declares the FILE_INDEX lifecycle contract (citadel-cli#1287).
// These values reproduce the prior runner-allowlist behavior exactly: the
// dedicated heavy lane, the cooperative mid-job cancel watch, the long watchdog
// tier, the index progress vocabulary, and a HANDLER-signed `index` work receipt
// (this handler calls attachWorkRecord itself, so the runner never signs for it).
func (h *FileIndexHandler) Capabilities() JobCapabilities {
	return JobCapabilities{
		CooperativeCancel: true,
		Lane:              LaneHeavy,
		Deadline:          DeadlineLong,
		Stages: []string{
			string(ProgressStagePlan),
			string(ProgressStageExtract),
			string(ProgressStageEmbed),
			string(ProgressStageUpsert),
			string(ProgressStagePrune),
		},
		WorkActions:  []string{WorkActionIndex},
		ReceiptOwner: ReceiptOwnerHandler,
	}
}

// Ensure FileIndexHandler declares its capabilities.
var _ CapabilityDeclarer = (*FileIndexHandler)(nil)

// NewFileIndexHandler creates a FileIndexHandler rooted at workspace.
func NewFileIndexHandler(workspace, dbPath string) *FileIndexHandler {
	return &FileIndexHandler{WorkspaceDir: workspace, DBPath: dbPath}
}

// Execute walks the requested path and incrementally updates the node-local
// index.
//
// Payload fields:
//   - path: root directory (or single file) to index; workspace-relative or
//     absolute. Required.
//   - model: TEI embedding model. Optional; defaults to CITADEL_EMBEDDING_MODEL
//     or defaultEmbeddingModel.
//   - file_pattern: optional glob to restrict indexed filenames (e.g. "*.md").
//   - prune: "true" (default) removes index entries for files that no longer
//     exist under the indexed root; "false" leaves them. Note: prune compares
//     against the files this run actually visited, so combining prune with a
//     narrowing file_pattern will also drop previously-indexed files that no
//     longer match the pattern. The blast radius is only the recreatable index
//     (never source data); the default whole-root, no-pattern run is safe.
//   - index: per-org index namespace (`org_<id>/<name>`, set by the coordinator).
//     Optional; absent uses the legacy single DB (aceteam#10876 C2).
//   - max_file_bytes / max_chunks_per_file: optional per-file caps (payload >
//     CITADEL_INDEX_MAX_FILE_BYTES / CITADEL_INDEX_MAX_CHUNKS_PER_FILE > default).
func (h *FileIndexHandler) Execute(ctx JobContext, job *nexus.Job) ([]byte, error) {
	path, ok := job.Payload["path"]
	if !ok || path == "" {
		return nil, fmt.Errorf("job payload missing 'path' field")
	}
	model := job.Payload["model"]
	if model == "" {
		model = defaultEmbeddingModel
		if env := os.Getenv("CITADEL_EMBEDDING_MODEL"); env != "" {
			model = env
		}
	}
	filePattern := job.Payload["file_pattern"]
	prune := job.Payload["prune"] != "false"
	// Per-file caps (configurable; aceteam#10876 C2). A file larger than
	// maxFileBytes is stream-read up to the cap and its head indexed (reported as
	// truncated) instead of being silently dropped; maxChunks bounds the chunks a
	// single file contributes.
	maxFileBytes := resolveIndexMaxFileBytes(job.Payload)
	maxChunks := resolveIndexMaxChunks(job.Payload)
	// Raw-size cap for PDF/DOCX documents, which are parsed whole rather than
	// head-read; the extracted text is still bounded by maxFileBytes.
	maxDocBytes := resolveIndexMaxDocBytes(job.Payload)

	// Work-receipt config (aceteam#10876 C7). Preflight the signer BEFORE the
	// (potentially long) walk, so a keyless dispatched node fails in milliseconds
	// with receipt_signing_unavailable rather than after embedding everything.
	// The zero-value (local/tests) config never signs and never fails closed.
	namespace := job.Payload["index"]
	workCfg := WorkReceiptConfig{
		Signer:     h.Signer,
		NodeID:     h.NodeID,
		Dispatched: h.Dispatched,
		Origin:     h.Origin,
		OrgID:      orgFromNamespace(namespace),
		now:        h.nowFn,
	}
	if err := workCfg.Preflight(); err != nil {
		return nil, err
	}

	validated, err := ValidateReadPathWithRoots(h.WorkspaceDir, resolveAuthorizedRoots(h.AuthorizedRoots), path, h.AllowOutsideWorkspace)
	if err != nil {
		return nil, fmt.Errorf("path validation failed: %w", err)
	}

	// Per-org namespace routing (aceteam#10876 C2): a payload `index`
	// (`org_<id>/<name>`) resolves to a confined per-namespace DB under
	// <node_config_dir>/indexes/; absent, the legacy single DB is used unchanged.
	store, resolvedDB, err := openIndexStore(job.Payload["index"], h.IndexesDir, h.DBPath, h.WorkspaceDir)
	if err != nil {
		return nil, err
	}
	defer store.Close()

	ctx.Log("info", "     - [Job %s] FILE_INDEX %s model=%q pattern=%q db=%q", job.ID, validated, model, filePattern, resolvedDB)

	// Cheap pre-count gives progress an estimate. The actual denominator evolves
	// during the real walk because files may be added between these traversals.
	total := countIndexCandidates(validated, filePattern, ctx)
	if err := ctx.Context().Err(); err != nil {
		return nil, fmt.Errorf("index planning cancelled: %w", err)
	}

	seen := make(map[string]struct{})
	var indexed, skipped, failed, embedded, chunksUpserted, filesSeen, done, inFlight int
	// Explicit, never-silent accounting for the large-file / chunk-cap cases
	// (aceteam#10876 C2): skippedTooLarge = large files we could not index at all
	// (binary/empty head); truncated = large text files whose HEAD was indexed;
	// chunkCapped = files that hit the per-file chunk cap.
	var skippedTooLarge, truncated, chunkCapped int
	// noTextLayer counts documents (PDF/DOCX) that parsed but held no text, such
	// as scanned PDFs. They are reported explicitly and never OCRed here.
	// byExtraction counts indexed files per recorded extraction method.
	var noTextLayer int
	byExtraction := map[string]int{}
	// Per-stage work manifest accounting (aceteam#10876 C7): the indexed files
	// (path + content hash) bind the receipt's input manifest, and bytesEmbedded
	// is the typed byte unit on the record.
	var manifestFiles []indexManifestFile
	var bytesEmbedded int64
	dim := 0
	cancelled := false
	stage := ProgressStagePlan
	embedOp := h.embeddingOp
	if embedOp == nil {
		embedOp = newTEIEmbeddingOperation(teiBaseURL())
	}
	emitProgress := func(current string, final, flush bool) {
		ctx.EmitProgress(ProgressEvent{
			Stage:    stage,
			Done:     done,
			Total:    total,
			Unit:     "files",
			Current:  current,
			InFlight: inFlight,
			Final:    final,
			Flush:    flush,
			Counts: map[string]int{
				"indexed":           indexed,
				"skipped":           skipped,
				"failed":            failed,
				"skipped_too_large": skippedTooLarge,
				"truncated":         truncated,
				"chunk_capped":      chunkCapped,
				"no_text_layer":     noTextLayer,
			},
		})
	}
	emitProgress("", false, false)

	stopAfterDisposition := func() error {
		if err := ctx.Context().Err(); err != nil {
			return err
		}
		soft := ctx.CancelRequestedNow()
		if err := ctx.Context().Err(); err != nil {
			return err
		}
		if soft {
			cancelled = true
			return filepath.SkipAll
		}
		return nil
	}
	finishDisposition := func(current string) error {
		done++
		inFlight = 0
		emitProgress(current, false, false)
		return stopAfterDisposition()
	}
	// observeCancellation gives the hard operation context precedence at every
	// cooperative boundary, including a predicate that makes cancellation newly
	// visible while it is evaluated.
	observeCancellation := func() error {
		if err := ctx.Context().Err(); err != nil {
			return err
		}
		soft := ctx.CancelRequestedNow()
		if err := ctx.Context().Err(); err != nil {
			return err
		}
		if soft {
			cancelled = true
		}
		return nil
	}

	walkErr := filepath.WalkDir(validated, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if p == validated {
				return err
			}
			return nil // skip unreadable entries
		}
		// Hard cancellation always wins over a simultaneously visible soft stop.
		if err := ctx.Context().Err(); err != nil {
			return err
		}
		if ctx.CancelRequestedNow() {
			cancelled = true
			return filepath.SkipAll
		}
		if isBotProfilesDir(p, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil // a symlinked file into the store: skip only this entry
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "__pycache__" || name == ".venv" || name == "vendor" || name == fileWriteChunkDir {
				return filepath.SkipDir
			}
			return nil
		}
		if filePattern != "" {
			matched, perr := filepath.Match(filePattern, d.Name())
			if perr != nil || !matched {
				return nil
			}
		}
		current := filepath.Base(p)
		filesSeen++
		inFlight = 1
		seen[p] = struct{}{}
		stage = ProgressStageEmbed
		emitProgress(current, false, false)
		info, err := d.Info()
		if err != nil {
			if hardErr := ctx.Context().Err(); hardErr != nil {
				return hardErr
			}
			failed++
			ctx.Log("error", "     - [Job %s] Failed to stat %s (%v); continuing", job.ID, p, err)
			return finishDisposition(current)
		}
		tooLarge := info.Size() > maxFileBytes
		var content []byte
		var hash string
		extraction := "text"
		wasIndexed := false
		hashChecked := false
		if kind := doctext.KindOf(p); kind != "" {
			// PDF/DOCX: parse the whole document (bounded) instead of reading raw
			// bytes. The skip identity is the raw file hash, so an unchanged
			// document is never re-parsed.
			tooLarge = false
			if info.Size() > maxDocBytes {
				skippedTooLarge++
				return finishDisposition(current)
			}
			rawHash, herr := hashFileSHA256(p)
			if herr != nil {
				if hardErr := ctx.Context().Err(); hardErr != nil {
					return hardErr
				}
				failed++
				ctx.Log("error", "     - [Job %s] Failed to read %s (%v); continuing", job.ID, p, herr)
				return finishDisposition(current)
			}
			hash = hashDocumentIndexFile(rawHash)
			var prev string
			prev, wasIndexed, herr = store.FileHashContext(ctx.Context(), p)
			if herr != nil {
				return fmt.Errorf("read prior hash for %s: %w", p, herr)
			}
			if hardErr := ctx.Context().Err(); hardErr != nil {
				return hardErr
			}
			if wasIndexed && prev == hash {
				skipped++
				return finishDisposition(current)
			}
			hashChecked = true
			// A file that already failed or held no text, unchanged since, is
			// not parsed again on every run.
			if oc, same, oerr := store.DocumentOutcomeContext(ctx.Context(), p, hash, failedOutcomeTTL); oerr != nil {
				return fmt.Errorf("read document outcome for %s: %w", p, oerr)
			} else if same {
				switch oc {
				case nodeindex.OutcomeNoText:
					noTextLayer++
					return finishDisposition(current)
				case nodeindex.OutcomeFailed:
					failed++
					ctx.Log("error", "     - [Job %s] %s failed text extraction earlier and is unchanged; not retrying", job.ID, current)
					return finishDisposition(current)
				}
			}
			maxText := int(maxFileBytes)
			if int64(maxText) != maxFileBytes || maxText <= 0 {
				maxText = int(^uint32(0) >> 1)
			}
			res, xerr := doctext.Extract(ctx.Context(), p, kind, doctext.Limits{MaxFileBytes: maxDocBytes, MaxTextBytes: maxText})
			switch {
			case xerr == nil:
			case ctx.Context().Err() != nil:
				return ctx.Context().Err()
			case errors.Is(xerr, doctext.ErrNoText):
				noTextLayer++
				ctx.Log("warn", "     - [Job %s] No extractable text in %s (scanned or image-only?); not indexed", job.ID, current)
				if wasIndexed {
					// The file now positively has no text: drop rows from an
					// earlier version so a search cannot return stale content.
					if derr := store.DeleteFileContext(ctx.Context(), p); derr != nil {
						return fmt.Errorf("drop stale index rows for %s: %w", p, derr)
					}
				}
				rememberDocumentOutcome(ctx, store, job.ID, p, hash, nodeindex.OutcomeNoText)
				return finishDisposition(current)
			case errors.Is(xerr, doctext.ErrTooLarge):
				skippedTooLarge++
				return finishDisposition(current)
			default:
				failed++
				ctx.Log("error", "     - [Job %s] Failed to extract text from %s (%v); continuing", job.ID, current, xerr)
				// Only a deterministic property of the file is remembered (see
				// doctext.Remember); a timeout, a signal death or a child that
				// could not run says nothing about the file.
				if doctext.Remember(xerr) {
					rememberDocumentOutcome(ctx, store, job.ID, p, hash, nodeindex.OutcomeFailed)
				}
				return finishDisposition(current)
			}
			content = []byte(res.Text)
			extraction = res.Method
			tooLarge = res.Truncated // text head indexed; counted as truncated
		} else {
			if tooLarge {
				// Stream-read the first maxFileBytes bytes (bounded memory) and index
				// that head instead of silently dropping the whole file (aceteam#10876
				// C2). A byte cut can land mid-rune, so drop any invalid trailing bytes.
				content, err = readIndexFileHead(p, maxFileBytes)
				if err != nil {
					if hardErr := ctx.Context().Err(); hardErr != nil {
						return hardErr
					}
					failed++
					ctx.Log("error", "     - [Job %s] Failed to read %s (%v); continuing", job.ID, p, err)
					return finishDisposition(current)
				}
				content = []byte(strings.ToValidUTF8(string(content), ""))
			} else {
				content, err = os.ReadFile(p)
				if err != nil {
					if hardErr := ctx.Context().Err(); hardErr != nil {
						return hardErr
					}
					// Previously a silent skip; now counted and logged (aceteam#10876 C2).
					failed++
					ctx.Log("error", "     - [Job %s] Failed to read %s (%v); continuing", job.ID, p, err)
					return finishDisposition(current)
				}
			}
			if len(content) == 0 || isBinaryContent(content) {
				// A large file whose head is binary/empty is genuinely not indexable;
				// report it explicitly (never folded into the generic skipped count).
				if tooLarge {
					skippedTooLarge++
				} else {
					skipped++
				}
				return finishDisposition(current)
			}

			hash = hashContent(content)
			if tooLarge {
				// The indexed content is the head only, so a plain head hash would
				// never notice a tail edit past the read budget (issue #1283).
				// Bind the skip identity to the full size and mtime as well.
				hash = hashTruncatedIndexFile(content, info.Size(), info.ModTime())
			}
		}
		if !hashChecked {
			prev, was, herr := store.FileHashContext(ctx.Context(), p)
			if herr != nil {
				return fmt.Errorf("read prior hash for %s: %w", p, herr)
			}
			if hardErr := ctx.Context().Err(); hardErr != nil {
				return hardErr
			}
			if was && prev == hash {
				skipped++
				return finishDisposition(current)
			}
		}

		chunks, capped := chunkTextLimited(string(content), chunkTargetBytes, maxChunks)
		if len(chunks) == 0 {
			if tooLarge {
				skippedTooLarge++
			} else {
				skipped++
			}
			return finishDisposition(current)
		}
		vecs, err := embedTexts(ctx.Context(), embedOp, model, chunks)
		if err != nil {
			if ctxErr := ctx.Context().Err(); ctxErr != nil {
				return fmt.Errorf("embed %s: %w", p, ctxErr)
			}
			if errors.Is(err, errTEINotReady) {
				// Readiness belongs to the entire operation. A dead service is
				// fatal, while individual requests against a ready service may
				// fail without abandoning the remaining files.
				return fmt.Errorf("embed %s: %w", p, err)
			}
			failed++
			ctx.Log("error", "     - [Job %s] Failed to embed %s (%s); continuing", job.ID, p, teiFailureCategory(err))
			return finishDisposition(current)
		}
		if err := ctx.Context().Err(); err != nil {
			return fmt.Errorf("embed %s: %w", p, err)
		}
		idxChunks := make([]nodeindex.Chunk, len(chunks))
		for i := range chunks {
			idxChunks[i] = nodeindex.Chunk{Index: i, Text: chunks[i], Embedding: vecs[i]}
		}
		if len(vecs) > 0 {
			dim = len(vecs[0])
		}
		stage = ProgressStageUpsert
		emitProgress(current, false, false)
		if err := store.UpsertFileExtractedContext(ctx.Context(), p, hash, info.ModTime().Unix(), info.Size(), model, dim, extraction, idxChunks); err != nil {
			return fmt.Errorf("upsert %s: %w", p, err)
		}
		if h.afterUpsert != nil {
			h.afterUpsert()
		}
		if err := ctx.Context().Err(); err != nil {
			return fmt.Errorf("upsert %s: %w", p, err)
		}
		indexed++
		byExtraction[extraction]++
		manifestFiles = append(manifestFiles, indexManifestFile{Path: p, SHA256: hash})
		bytesEmbedded += int64(len(content))
		if tooLarge {
			truncated++ // head indexed; file was larger than the read budget
		}
		if capped {
			chunkCapped++ // hit the per-file chunk cap; the tail was not indexed
		}
		embedded += len(chunks)
		chunksUpserted += len(idxChunks)
		return finishDisposition(current)
	})
	if walkErr != nil {
		return nil, fmt.Errorf("index walk failed: %w", walkErr)
	}
	if err := observeCancellation(); err != nil {
		return nil, fmt.Errorf("index walk cancelled: %w", err)
	}

	// Prune entries whose files vanished from disk under the indexed root. Only
	// on a COMPLETE walk: on a cancelled walk `seen` is partial by construction,
	// so pruning against it would delete every not-yet-visited file's index entry
	// (data loss). A partial index is left consistent and a re-dispatch resumes
	// via the content-hash skip.
	removed := 0
	if !cancelled && prune {
		stage = ProgressStagePrune
		emitProgress("", false, false)
		if err := observeCancellation(); err != nil {
			return nil, fmt.Errorf("index prune cancelled: %w", err)
		}
		if !cancelled {
			known, err := store.IndexedPathsContext(ctx.Context())
			if err != nil {
				return nil, fmt.Errorf("list indexed paths: %w", err)
			}
			if err := observeCancellation(); err != nil {
				return nil, fmt.Errorf("index prune cancelled: %w", err)
			}
			rootPrefix := validated + string(filepath.Separator)
			for knownPath := range known {
				if cancelled {
					break
				}
				if knownPath != validated && !strings.HasPrefix(knownPath, rootPrefix) {
					continue // outside the indexed root; leave it
				}
				if _, present := seen[knownPath]; present {
					continue
				}
				if err := observeCancellation(); err != nil {
					return nil, fmt.Errorf("index prune cancelled: %w", err)
				}
				if cancelled {
					break
				}
				if err := store.DeleteFileContext(ctx.Context(), knownPath); err != nil {
					return nil, fmt.Errorf("prune %s: %w", knownPath, err)
				}
				removed++
				if h.afterDelete != nil {
					h.afterDelete()
				}
				if err := observeCancellation(); err != nil {
					return nil, fmt.Errorf("index prune cancelled: %w", err)
				}
				emitProgress(filepath.Base(knownPath), false, false)
				if err := observeCancellation(); err != nil {
					return nil, fmt.Errorf("index prune cancelled: %w", err)
				}
			}
			if !cancelled {
				// Forget remembered document outcomes for files that vanished.
				if err := store.PruneDocumentOutcomesContext(ctx.Context(), func(op string) bool {
					if op != validated && !strings.HasPrefix(op, rootPrefix) {
						return true
					}
					_, present := seen[op]
					return present
				}); err != nil {
					return nil, fmt.Errorf("prune document outcomes: %w", err)
				}
			}
		}
	}
	if err := observeCancellation(); err != nil {
		return nil, fmt.Errorf("index operation cancelled: %w", err)
	}

	status := "completed"
	checkpoint := "complete"
	if cancelled {
		status = "cancelled"
		checkpoint = "partial"
	}
	if cancelled {
		emitProgress("", false, true)
	} else {
		total = done
		emitProgress("", true, false)
	}

	out := map[string]any{
		"files_seen":              filesSeen,
		"files_indexed":           indexed,
		"files_skipped":           skipped,
		"files_failed":            failed,
		"files_removed":           removed,
		"files_skipped_too_large": skippedTooLarge,
		"files_truncated":         truncated,
		"files_chunk_capped":      chunkCapped,
		"files_no_text_layer":     noTextLayer,
		"files_by_extraction":     byExtraction,
		"chunks_upserted":         chunksUpserted,
		"chunks_embedded":         embedded,
		"model":                   model,
		"dim":                     dim,
		"status":                  status,
		"checkpoint":              checkpoint,
	}

	// Attach the signed work receipt + typed-unit record (aceteam#10876 C7). The
	// input manifest binds the index NAMESPACE (empty for the legacy single DB),
	// so two orgs indexing byte-identical content produce DISTINCT receipts. On a
	// dispatched node that cannot sign, this returns ErrReceiptSigningUnavailable
	// and the job fails closed (terminal, no retry). Keys are added alongside the
	// existing result keys above; none is renamed or removed (the C1/C2 contract).
	sort.Slice(manifestFiles, func(i, j int) bool { return manifestFiles[i].Path < manifestFiles[j].Path })
	inputManifest := indexInputManifest{
		Action: WorkActionIndex,
		Index:  namespace,
		Root:   validated,
		Model:  model,
		Files:  manifestFiles,
	}
	outputManifest := indexOutputManifest{
		Action:         WorkActionIndex,
		Index:          namespace,
		Model:          model,
		FilesIndexed:   indexed,
		FilesRemoved:   removed,
		ChunksUpserted: chunksUpserted,
		ChunksEmbedded: embedded,
		Dim:            dim,
		Status:         status,
	}
	units := map[string]int64{
		"files_indexed":   int64(indexed),
		"files_removed":   int64(removed),
		"chunks_upserted": int64(chunksUpserted),
		"chunks_embedded": int64(embedded),
		"bytes":           bytesEmbedded,
	}
	if err := workCfg.attachWorkRecord(out, job.ID, WorkActionIndex, inputManifest, outputManifest, units); err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// indexManifestFile binds one indexed file (path + full content hash) into the
// index work receipt's input manifest. The path is hashed into input_sha256,
// never disclosed.
type indexManifestFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// indexInputManifest is the per-stage input binding for a FILE_INDEX work
// receipt. The Index (namespace) field is what makes two orgs indexing
// byte-identical content produce distinct receipts (aceteam#10876 C7).
type indexInputManifest struct {
	Action string              `json:"action"`
	Index  string              `json:"index"`
	Root   string              `json:"root"`
	Model  string              `json:"model"`
	Files  []indexManifestFile `json:"files"`
}

// indexOutputManifest binds what the index stage produced.
type indexOutputManifest struct {
	Action         string `json:"action"`
	Index          string `json:"index"`
	Model          string `json:"model"`
	FilesIndexed   int    `json:"files_indexed"`
	FilesRemoved   int    `json:"files_removed"`
	ChunksUpserted int    `json:"chunks_upserted"`
	ChunksEmbedded int    `json:"chunks_embedded"`
	Dim            int    `json:"dim"`
	Status         string `json:"status"`
}

// countIndexCandidates walks root and counts files matching filePattern (and not
// under a skipped noise directory) WITHOUT reading them, so FILE_INDEX progress
// can report done/total. It stops early (returning the partial count) when a
// cooperative or hard cancellation is observed, so it never blocks the graceful
// stop; a best-effort denominator is fine.
func countIndexCandidates(root, filePattern string, ctx JobContext) int {
	count := 0
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			return nil
		}
		if ctx.Context().Err() != nil || ctx.CancelRequestedNow() {
			return filepath.SkipAll
		}
		if isBotProfilesDir(p, d) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil // a symlinked file into the store: skip only this entry
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "__pycache__" || name == ".venv" || name == "vendor" || name == fileWriteChunkDir {
				return filepath.SkipDir
			}
			return nil
		}
		if filePattern != "" {
			matched, perr := filepath.Match(filePattern, d.Name())
			if perr != nil || !matched {
				return nil
			}
		}
		count++
		return nil
	})
	return count
}

// readIndexFileHead reads up to maxBytes from the file at path, bounding memory
// for a file larger than the read budget (aceteam#10876 C2): instead of
// os.ReadFile-ing a multi-GB file whole, it reads only the head that will be
// chunked. The caller indexes this head and reports the file as truncated, so a
// large text file is partially indexed rather than silently dropped. The hash is
// computed over this same head plus the file size and mtime
// (hashTruncatedIndexFile), so a tail edit past the budget forces a re-index
// while an unchanged large file still skips.
func readIndexFileHead(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

// hashContent returns the full lowercase hex SHA-256 of content. The two-tier
// index dedups across the central and node tiers by this full hash (aceteam#6087
// standardizes on full sha256, replacing memory's 16-hex truncation).
func hashContent(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// hashTruncatedIndexFile binds a truncated file's unchanged-skip identity to
// more than the indexed head: the head bytes plus the file's full size and
// mtime. A tail edit past the read budget changes the size (append/truncate)
// or the mtime (in-place edit), so the stored hash no longer matches and the
// file is re-indexed instead of being skipped as unchanged (issue #1283). The
// domain separator keeps this hash distinct from hashContent over the same
// bytes. An unchanged large file still skips: size, mtime and head are all
// stable across runs.
func hashTruncatedIndexFile(content []byte, size int64, modTime time.Time) string {
	h := sha256.New()
	fmt.Fprintf(h, "citadel:truncated-file-index:v1:%d:%d:", size, modTime.UnixNano())
	h.Write(content)
	return hex.EncodeToString(h.Sum(nil))
}

// failedOutcomeTTL bounds how long a remembered "failed" outcome suppresses a
// retry of an unchanged file, in case the cause was outside the file's bytes.
const failedOutcomeTTL = 7 * 24 * time.Hour

// rememberDocumentOutcome records a per-file extraction outcome. It is
// best-effort: failing to remember only costs a re-parse on the next run.
func rememberDocumentOutcome(ctx JobContext, store *nodeindex.Store, jobID, path, hash, outcome string) {
	if err := store.SetDocumentOutcomeContext(ctx.Context(), path, hash, outcome); err != nil {
		ctx.Log("warn", "     - [Job %s] could not remember extraction outcome for %s: %v", jobID, filepath.Base(path), err)
	}
}

// hashFileSHA256 streams the file at path through SHA-256 (hex).
func hashFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashDocumentIndexFile is the skip identity of an extracted document: the raw
// file hash bound to the extractor version, so a document is re-indexed when
// extraction changes and is never re-parsed while the file is unchanged. The
// domain separator keeps it distinct from hashContent over the same bytes.
func hashDocumentIndexFile(rawSHA256 string) string {
	h := sha256.New()
	fmt.Fprintf(h, "citadel:document-index:v1:%s:%s", doctext.Version, rawSHA256)
	return hex.EncodeToString(h.Sum(nil))
}

// chunkText splits text into paragraph-aware chunks of roughly chunkTargetBytes,
// capped at maxChunksPerFile. It is the default-caps wrapper over
// chunkTextLimited; callers that need the configurable caps or the "was it
// capped" signal call chunkTextLimited directly.
func chunkText(text string) []string {
	chunks, _ := chunkTextLimited(text, chunkTargetBytes, maxChunksPerFile)
	return chunks
}

// chunkTextLimited splits text into paragraph-aware chunks of roughly
// targetBytes. Paragraphs (blank-line separated) are accumulated until the
// target is exceeded; a single paragraph larger than the target is hard-split on
// a rune boundary so no chunk grows unbounded. It returns at most maxChunks
// chunks, and capped reports whether the cap truncated the output (so the caller
// can report the truncation explicitly rather than dropping the tail silently —
// aceteam#10876 C2). targetBytes/maxChunks default to the package consts when
// non-positive.
func chunkTextLimited(text string, targetBytes, maxChunks int) (chunks []string, capped bool) {
	if targetBytes <= 0 {
		targetBytes = chunkTargetBytes
	}
	if maxChunks <= 0 {
		maxChunks = maxChunksPerFile
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, false
	}
	paras := splitParagraphs(text)

	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			chunks = append(chunks, strings.TrimSpace(cur.String()))
			cur.Reset()
		}
	}
	for _, para := range paras {
		for len(para) > targetBytes {
			// Hard-split an oversized paragraph on a rune boundary.
			cut := runeSafeCut(para, targetBytes)
			flush()
			chunks = append(chunks, strings.TrimSpace(para[:cut]))
			para = para[cut:]
			if len(chunks) >= maxChunks {
				return chunks[:maxChunks], true
			}
		}
		if cur.Len() > 0 && cur.Len()+len(para) > targetBytes {
			flush()
		}
		if cur.Len() > 0 {
			cur.WriteString("\n\n")
		}
		cur.WriteString(para)
		if len(chunks) >= maxChunks {
			return chunks[:maxChunks], true
		}
	}
	flush()
	if len(chunks) > maxChunks {
		return chunks[:maxChunks], true
	}
	return chunks, false
}

// splitParagraphs splits on blank lines, dropping empty paragraphs.
func splitParagraphs(text string) []string {
	raw := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// runeSafeCut returns a cut index <= maxBytes that does not split a UTF-8 rune.
func runeSafeCut(s string, maxBytes int) int {
	if maxBytes >= len(s) {
		return len(s)
	}
	cut := maxBytes
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	if cut == 0 {
		return maxBytes // no rune boundary found; fall back to a hard cut
	}
	return cut
}

// utf8RuneStart reports whether b is the first byte of a UTF-8 rune (i.e. not a
// 10xxxxxx continuation byte).
func utf8RuneStart(b byte) bool {
	return b&0xC0 != 0x80
}

// resolveIndexDBPath returns the node-local index database path. Precedence:
// explicit dbPath > CITADEL_INDEX_DB env > "index.db" beside the workspace's
// parent (default ~/citadel-node/index.db when workspace is ~/citadel-node/workspace).
func resolveIndexDBPath(dbPath, workspace string) string {
	if dbPath != "" {
		return dbPath
	}
	if env := os.Getenv("CITADEL_INDEX_DB"); env != "" {
		return env
	}
	if workspace != "" {
		return filepath.Join(filepath.Dir(filepath.Clean(workspace)), "index.db")
	}
	return "index.db"
}

// DefaultEmbeddingModel is the TEI model used for node-local indexing/search
// when none is specified. Exported so local surfaces (the rag package, the
// `citadel rag` CLI) report the same model the job handlers embed with.
const DefaultEmbeddingModel = defaultEmbeddingModel

// ResolveIndexDBPath exposes the node-local index db-path resolution so callers
// outside this package (the rag service, CLI) land on the SAME index.db a
// running worker's FILE_INDEX writes to. Precedence: explicit dbPath >
// CITADEL_INDEX_DB > "index.db" beside the workspace's parent.
func ResolveIndexDBPath(dbPath, workspace string) string {
	return resolveIndexDBPath(dbPath, workspace)
}

// ResolveEmbeddingModel returns the effective embedding model for a given
// (optional) override, applying the same defaulting the FILE_INDEX /
// FILE_SEMANTIC_SEARCH handlers use: override > CITADEL_EMBEDDING_MODEL >
// DefaultEmbeddingModel. Keeping this in one place stops the local surface from
// drifting from the model the handlers actually embed with.
func ResolveEmbeddingModel(override string) string {
	if override != "" {
		return override
	}
	if env := os.Getenv("CITADEL_EMBEDDING_MODEL"); env != "" {
		return env
	}
	return defaultEmbeddingModel
}

// atoiDefault parses s as an int, returning def on any error or empty input.
func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// Ensure FileIndexHandler implements JobHandler.
var _ JobHandler = (*FileIndexHandler)(nil)
