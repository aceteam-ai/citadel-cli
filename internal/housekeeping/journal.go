package housekeeping

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"time"
)

var (
	ErrJournalInput       = errors.New("housekeeping_journal_input_invalid")
	ErrJournalBusy        = errors.New("housekeeping_journal_busy")
	ErrJournalHeld        = errors.New("housekeeping_journal_unsettled")
	ErrJournalIO          = errors.New("housekeeping_journal_io_failed")
	ErrJournalClosed      = errors.New("housekeeping_journal_closed")
	ErrJournalFull        = errors.New("housekeeping_journal_capacity_reached")
	ErrJournalUnsupported = errors.New("housekeeping_journal_platform_unsupported")
)

// maxJournalReceipts bounds growth from this writer. Exhaustion requires
// separately reviewed operator maintenance, never automatic receipt deletion.
const maxJournalReceipts = 256

// CleanupRecord contains aliases and measured allocation only, never paths or
// command output. FreedBytes must not be populated with logical-size estimates.
type CleanupRecord struct {
	Version    int       `json:"version"`
	RunID      string    `json:"run_id"`
	TargetID   string    `json:"target_id"`
	Kind       string    `json:"kind"`
	StartedAt  time.Time `json:"started_at"`
	SettledAt  time.Time `json:"settled_at,omitzero"`
	Outcome    string    `json:"outcome"`
	FreedBytes uint64    `json:"freed_bytes"`
	SkipReason string    `json:"skip_reason,omitempty"`
}

// CleanupRun owns the journal lock, NOT a cache/worktree exclusion lock.
// A future native executor must separately prevent producers from entering,
// establish ownership and complete handle-free settlement. The journal alone,
// an advisory plan, or a process lock never authorizes pruning.
//
// RunNativePrune is the only production caller, and only for a tool-native
// prune; whole-entry removal is not wired. The caller must supply an exclusively
// owned, private journal root and keep it open until Close. Journal entries must
// not be changed externally while a CleanupRun is held. Unknown/crashed runs
// deliberately have no automatic recovery path.
type CleanupRun struct {
	mu      sync.Mutex
	root    *os.Root
	lock    *os.File
	record  CleanupRecord
	settled bool
}

// BeginCleanup fsyncs a pending record and its directory before returning.
// A surviving pending marker blocks later runs even after the process lock is
// released. Thus a crashed launcher cannot permit cleanup while detached work
// might still hold handles. Existing markers are never adopted or overwritten.
func BeginCleanup(root *os.Root, now time.Time, id, kind string) (*CleanupRun, error) {
	if root == nil || now.IsZero() || !targetID.MatchString(id) || !journalKind(kind) {
		return nil, ErrJournalInput
	}
	lock, err := lockJournal(root)
	if err != nil {
		return nil, err
	}
	run := &CleanupRun{root: root, lock: lock}
	ok := false
	defer func() {
		if !ok {
			_ = run.Close()
		}
	}()
	if _, err := root.Lstat("pending.json"); !os.IsNotExist(err) {
		if err == nil {
			return nil, ErrJournalHeld
		}
		return nil, ErrJournalIO
	}
	if err := journalCapacity(root); err != nil {
		return nil, err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, ErrJournalIO
	}
	run.record = CleanupRecord{Version: 1, RunID: hex.EncodeToString(nonce[:]), TargetID: id, Kind: kind, StartedAt: now.UTC(), Outcome: "pending"}
	if err := writeJournalRecord(root, "pending.json", run.record); err != nil {
		return nil, err
	}
	ok = true
	return run, nil
}

// All entries except the verified lock consume capacity, even unknown ones.
// Read a bounded number of names without opening receipts or following links.
// The process lock and exclusive-root contract serialize this reservation with
// settlement, which can create exactly one terminal receipt for this run.
func journalCapacity(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return ErrJournalIO
	}
	names, readErr := f.Readdirnames(maxJournalReceipts + 2)
	closeErr := f.Close()
	if (readErr != nil && readErr != io.EOF) || closeErr != nil {
		return ErrJournalIO
	}
	count := 0
	for _, name := range names {
		if name != "journal.lock" {
			count++
		}
	}
	if count >= maxJournalReceipts {
		return ErrJournalFull
	}
	return nil
}

func journalKind(kind string) bool {
	switch kind {
	case "go_build_cache", "pnpm_store", "npm_cache", "uv_cache", "gradle_cache", "playwright_cache", "docker_builder_cache", "scratch", "worktree":
		return true
	}
	return false
}

// Settle records a completed, handle-free operation before releasing its pending
// marker. It must be called ONLY by the original trusted native executor after
// every child has settled and it is safe to admit producers again. On failure
// or uncertain settlement, call Close instead; the durable hold remains.
// RunNativePrune settles only after the tool has exited successfully. It is
// not exposed through stdin, platform jobs or a timer.
func (run *CleanupRun) Settle(now time.Time, freedBytes uint64) error {
	return run.settle(now, "completed", freedBytes, "")
}

// Skip records a fixed reason and zero freed bytes. The trusted caller may
// use this only before any destructive work has started; it must not turn an
// uncertain or failed cleanup into a settled skip. There is no CLI caller.
func (run *CleanupRun) Skip(now time.Time, reason string) error {
	if !journalSkipReason(reason) {
		return ErrJournalInput
	}
	return run.settle(now, "skipped", 0, reason)
}

func journalSkipReason(reason string) bool {
	switch reason {
	case "policy_disabled", "protected_target", "target_missing", "free_space_unknown", "free_space_sufficient",
		"observation_missing", "observation_stale", "observation_future", "open_handles", "open_handles_unknown",
		"in_use", "in_use_unknown", "worktree_not_proven_clean", "worktree_not_proven_pushed", "age_unknown", "too_young":
		return true
	}
	return false
}

func (run *CleanupRun) settle(now time.Time, outcome string, freedBytes uint64, skipReason string) error {
	if run == nil {
		return ErrJournalInput
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.lock == nil || run.settled {
		return ErrJournalClosed
	}
	if now.Before(run.record.StartedAt) || now.IsZero() {
		return ErrJournalInput
	}
	// Verify our exact marker before writing the terminal receipt. This check
	// is additional corruption detection, not external-writer coordination.
	f, err := run.root.Open("pending.json")
	if err != nil {
		return ErrJournalIO
	}
	data, readErr := io.ReadAll(io.LimitReader(f, 4097))
	closeErr := f.Close()
	expected, _ := json.Marshal(run.record)
	if readErr != nil || closeErr != nil || string(data) != string(expected)+"\n" {
		return ErrJournalHeld
	}
	final := run.record
	final.Outcome, final.SettledAt, final.FreedBytes, final.SkipReason = outcome, now.UTC(), freedBytes, skipReason
	if err := writeJournalRecord(run.root, "run-"+final.RunID+".json", final); err != nil {
		return err
	}
	// The terminal receipt is durable first. If removal/directory sync fails,
	// do not claim success; no other run can enter until Close releases flock.
	if err := run.root.Remove("pending.json"); err != nil {
		return ErrJournalIO
	}
	if err := syncJournalRoot(run.root); err != nil {
		return err
	}
	run.settled = true
	return nil
}

// Close releases only the process lock. It never removes a pending record and
// never settles a run on defer, cancellation, exception or process exit.
func (run *CleanupRun) Close() error {
	if run == nil {
		return nil
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.lock == nil {
		return nil
	}
	err := run.lock.Close()
	run.lock = nil
	if err != nil {
		return ErrJournalIO
	}
	return nil
}

func writeJournalRecord(root *os.Root, name string, record CleanupRecord) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return ErrJournalIO
	}
	// A partial pending file is intentional: failed persistence must hold the
	// next run, not silently clean up the only evidence of uncertain state.
	writeErr := json.NewEncoder(f).Encode(record)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil {
		return ErrJournalIO
	}
	return syncJournalRoot(root)
}

func syncJournalRoot(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return ErrJournalIO
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	if syncErr != nil || closeErr != nil {
		return ErrJournalIO
	}
	return nil
}
