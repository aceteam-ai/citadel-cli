package usage

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// PayloadVersion is the wire version of the usage stream payload the publisher
// emits (cmd/work.go's usageStreamEntry). "2.0" (aceteam#10876 C7) added work
// attribution (origin/org_id/work_action), typed units, and the receipt manifest
// binding. "3.0" (citadel-cli#1287) added the flow-attribution fields
// (flow_run_id/flow_node_id/delegated_node_id/node_uid/receipt_ids). "4.0"
// (aceteam#11146 / citadel-cli#1291) adds the signed work-receipt BODIES
// (receipts[] + receiptsTruncated) so central can attest them. The aceteam
// consumer tolerates the version informationally (extra="ignore" + omitempty
// fields), so a "4.0" record with no receipts is wire-identical to a "3.0" one;
// the bump is for provenance.
const PayloadVersion = "4.0"

// PublishFunc sends a batch of usage records to an external system (e.g., Redis).
// It should return an error if the publish fails.
type PublishFunc func(ctx context.Context, records []UsageRecord) error

// SyncerConfig holds configuration for the background syncer.
type SyncerConfig struct {
	// Store is the local usage database
	Store *Store

	// PublishFn sends records to the external system
	PublishFn PublishFunc

	// Interval between sync cycles (default: 60s)
	Interval time.Duration

	// BatchSize is the max records per sync cycle (default: 50)
	BatchSize int

	// LogFn is called for log messages (optional)
	LogFn func(level, msg string)
}

// Syncer periodically syncs unsynced usage records to an external system.
type Syncer struct {
	store     *Store
	publishFn PublishFunc
	interval  time.Duration
	batchSize int
	logFn     func(level, msg string)

	// pruneMu guards lastPrune. SyncOnce may be called concurrently and the
	// background loop reads the same field, so both the check and the update
	// happen under it.
	pruneMu   sync.Mutex
	lastPrune time.Time
}

// NewSyncer creates a new usage syncer.
func NewSyncer(cfg SyncerConfig) *Syncer {
	interval := cfg.Interval
	if interval == 0 {
		interval = 60 * time.Second
	}
	batchSize := cfg.BatchSize
	if batchSize == 0 {
		batchSize = 50
	}
	return &Syncer{
		store:     cfg.Store,
		publishFn: cfg.PublishFn,
		interval:  interval,
		batchSize: batchSize,
		logFn:     cfg.LogFn,
	}
}

// Synced rows are kept for a while so a recent record is still inspectable
// locally, then pruned. Pruning runs at most once per pruneEvery, separate from
// the (shorter) sync interval.
const (
	syncedRetention = 30 * 24 * time.Hour
	pruneEvery      = time.Hour
)

// Start runs the sync loop until the context is cancelled.
// On shutdown, performs a final drain to publish any remaining records.
func (s *Syncer) Start(ctx context.Context) error {
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Final drain: try to sync remaining records with a short timeout.
			// The store is shutting down, so do not prune here; the next start
			// does that.
			drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.syncOnce(drainCtx, false)
			cancel()
			return ctx.Err()
		case <-ticker.C:
			s.syncOnce(ctx, true)
		}
	}
}

// SyncOnce performs a single sync cycle. Exported for testing.
func (s *Syncer) SyncOnce(ctx context.Context) {
	s.syncOnce(ctx, true)
}

// maxDrainPages bounds how many QueryUnsynced pages one syncOnce drains, so a
// backlog accumulated while offline (the "offline for an hour" case) is fully
// drained on reconnect in a single cycle rather than batchSize-per-tick over
// many minutes — while still terminating if MarkSynced ever silently no-ops.
const maxDrainPages = 10000

// syncOnce drains unsynced records to the publish target. Each record is
// published INDIVIDUALLY and marked synced immediately on success, so a failure
// partway through a page never re-sends an already-published record on the next
// cycle (exactly-once at the ledger, combined with the unique-job_id INSERT OR
// IGNORE dedup on the insert side). The first publish error ends the cycle; the
// unpublished remainder stays unsynced and is retried next cycle. When prune is
// true it also removes synced rows past syncedRetention, at most once per
// pruneEvery.
func (s *Syncer) syncOnce(ctx context.Context, prune bool) {
	published := 0
	for page := 0; page < maxDrainPages; page++ {
		if ctx.Err() != nil {
			return
		}
		records, err := s.store.QueryUnsynced(s.batchSize)
		if err != nil {
			s.log("warning", fmt.Sprintf("usage sync: query failed: %v", err))
			return
		}
		if len(records) == 0 {
			break
		}
		for _, r := range records {
			if err := s.publishFn(ctx, []UsageRecord{r}); err != nil {
				s.log("warning", fmt.Sprintf("usage sync: publish failed after %d (job %s): %v", published, r.JobID, err))
				if published > 0 {
					s.log("info", fmt.Sprintf("usage sync: published %d records", published))
				}
				return
			}
			if err := s.store.MarkSynced([]int64{r.ID}); err != nil {
				s.log("warning", fmt.Sprintf("usage sync: mark synced failed (job %s): %v", r.JobID, err))
				return
			}
			published++
		}
	}
	if published > 0 {
		s.log("info", fmt.Sprintf("usage sync: published %d records", published))
	}
	if prune {
		s.pruneSynced(ctx)
	}
}

// pruneSynced removes synced records older than syncedRetention, at most once
// per pruneEvery. A cancelled context skips pruning so shutdown is not delayed.
func (s *Syncer) pruneSynced(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	now := time.Now()
	if !s.lastPrune.IsZero() && now.Sub(s.lastPrune) < pruneEvery {
		return
	}
	n, err := s.store.PruneSyncedBefore(ctx, now.Add(-syncedRetention))
	if err != nil {
		s.log("warning", fmt.Sprintf("usage prune: %v", err))
		return
	}
	s.lastPrune = now
	if n > 0 {
		s.log("info", fmt.Sprintf("usage prune: removed %d synced records", n))
	}
}

func (s *Syncer) log(level, msg string) {
	if s.logFn != nil {
		s.logFn(level, msg)
	}
}
