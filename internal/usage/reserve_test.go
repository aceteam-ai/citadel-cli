package usage

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func reservedRecord(jobID string) UsageRecord {
	now := time.Now().UTC().Truncate(time.Second)
	return UsageRecord{
		JobID:          jobID,
		JobType:        "mesh_chat",
		Model:          "m",
		Status:         "pending",
		StartedAt:      now,
		CompletedAt:    now,
		CallerStableID: "node-stable-1",
		CallerOwnerID:  "owner-1",
	}
}

// A held reservation is durable but invisible to the outbox until Finalize.
func TestReserveIsHeldUntilFinalize(t *testing.T) {
	store, err := OpenStore(tempDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	id, err := store.Reserve(reservedRecord("job-held"))
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	got, err := store.QueryUnsynced(10)
	if err != nil || len(got) != 0 {
		t.Fatalf("held reservation must not be drainable: %v %v", got, err)
	}

	done := reservedRecord("job-held")
	done.Status = "success"
	done.Backend = "vllm"
	done.PromptTokens, done.CompletionTokens, done.TotalTokens = 7, 11, 18
	done.DurationMs = 1234
	done.CompletedAt = done.StartedAt.Add(time.Second)
	done.Units = map[string]int64{"requests": 1}
	if err := store.Finalize(id, done); err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	got, err = store.QueryUnsynced(10)
	if err != nil || len(got) != 1 {
		t.Fatalf("finalized record must be drainable once: %v %v", got, err)
	}
	r := got[0]
	if r.Status != "success" || r.Backend != "vllm" || r.TotalTokens != 18 || r.DurationMs != 1234 {
		t.Errorf("finalize lost outcome fields: %+v", r)
	}
	if r.CallerStableID != "node-stable-1" || r.CallerOwnerID != "owner-1" {
		t.Errorf("caller identity not persisted: %+v", r)
	}
	if r.Units["requests"] != 1 {
		t.Errorf("units lost: %+v", r.Units)
	}

	// A record cannot be finalized twice.
	if err := store.Finalize(id, done); err == nil {
		t.Error("second Finalize must fail")
	}
}

// Exactly-once through the real syncer: the held row is skipped, the finalized
// row is published once.
func TestReserveFinalizeDrainsExactlyOnce(t *testing.T) {
	store, err := OpenStore(tempDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	var published []UsageRecord
	syncer := NewSyncer(SyncerConfig{Store: store, PublishFn: func(_ context.Context, rs []UsageRecord) error {
		published = append(published, rs...)
		return nil
	}})

	id, err := store.Reserve(reservedRecord("job-x"))
	if err != nil {
		t.Fatal(err)
	}
	syncer.SyncOnce(context.Background())
	if len(published) != 0 {
		t.Fatalf("syncer published a held reservation: %+v", published)
	}
	if err := store.Finalize(id, reservedRecord("job-x")); err != nil {
		t.Fatal(err)
	}
	syncer.SyncOnce(context.Background())
	syncer.SyncOnce(context.Background())
	if len(published) != 1 || published[0].CallerStableID != "node-stable-1" {
		t.Fatalf("want exactly one published record with caller identity, got %+v", published)
	}
}

func TestReserveDuplicateJobIDIsAnError(t *testing.T) {
	store, err := OpenStore(tempDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Reserve(reservedRecord("dup")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reserve(reservedRecord("dup")); err == nil {
		t.Error("a colliding job id must fail, not be silently dropped")
	}
}

// A crash between Reserve and Finalize must still yield one visible record, but
// only once the reservation is older than the bound: a reservation another live
// process is still serving must not be released under it.
func TestReleaseHeldBeforeOnlyReleasesStaleReservations(t *testing.T) {
	store, err := OpenStore(tempDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC().Truncate(time.Second)
	stale := reservedRecord("crashed")
	stale.StartedAt, stale.CompletedAt = now.Add(-time.Hour), now.Add(-time.Hour)
	fresh := reservedRecord("live")
	fresh.StartedAt, fresh.CompletedAt = now, now
	for _, r := range []UsageRecord{stale, fresh} {
		if _, err := store.Reserve(r); err != nil {
			t.Fatal(err)
		}
	}
	n, err := store.ReleaseHeldBefore(now.Add(-10*time.Minute), now)
	if err != nil || n != 1 {
		t.Fatalf("ReleaseHeldBefore = %d, %v; want 1", n, err)
	}
	got, _ := store.QueryUnsynced(10)
	if len(got) != 1 || got[0].JobID != "crashed" {
		t.Fatalf("only the stale reservation may be released: %+v", got)
	}
	if r := got[0]; r.Status != "failed" || r.ErrorMessage != "interrupted" || r.CallerStableID != "node-stable-1" {
		t.Errorf("interrupted record malformed: %+v", r)
	}
	if n, _ := store.ReleaseHeldBefore(now.Add(-10*time.Minute), now); n != 0 {
		t.Errorf("second release freed %d rows", n)
	}
	// The live one can still finish normally.
	var liveID int64
	if err := store.db.QueryRow(`SELECT id FROM job_usage WHERE job_id='live'`).Scan(&liveID); err != nil {
		t.Fatal(err)
	}
	if err := store.Finalize(liveID, fresh); err != nil {
		t.Errorf("a live reservation was released under its owner: %v", err)
	}
}

// Many writers at once, through a pool of connections: every Reserve and
// Finalize must succeed (busy_timeout applies to every pooled connection), or a
// served call is refused for a lock that would have cleared in milliseconds.
func TestConcurrentReserveFinalizeNeverFailsOnLock(t *testing.T) {
	store, err := OpenStore(tempDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const workers, rounds = 16, 5
	errs := make(chan error, workers*rounds*2)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				r := reservedRecord(fmt.Sprintf("c-%d-%d", w, i))
				id, err := store.Reserve(r)
				if err != nil {
					errs <- fmt.Errorf("reserve: %w", err)
					continue
				}
				if err := store.Finalize(id, r); err != nil {
					errs <- fmt.Errorf("finalize: %w", err)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	var n int
	for err := range errs {
		n++
		if n <= 3 {
			t.Error(err)
		}
	}
	if n > 0 {
		t.Fatalf("%d of %d operations failed", n, workers*rounds*2)
	}
	got, _ := store.QueryUnsynced(workers * rounds * 2)
	if len(got) != workers*rounds {
		t.Errorf("want %d records, got %d", workers*rounds, len(got))
	}
}

// A connection the pool opens later (after the idle one is dropped) must still
// carry the busy timeout and WAL: the pragmas live in the DSN, not in a one-off
// Exec that only configured the first connection.
func TestEveryNewConnectionHasBusyTimeoutAndWAL(t *testing.T) {
	store, err := OpenStore(tempDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.db.SetMaxIdleConns(0) // every statement now opens a fresh connection
	for i := 0; i < 4; i++ {
		var bt int
		if err := store.db.QueryRow("PRAGMA busy_timeout").Scan(&bt); err != nil || bt != 5000 {
			t.Errorf("connection %d busy_timeout = %d, %v; want 5000", i, bt, err)
		}
		var mode string
		if err := store.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
			t.Errorf("connection %d journal_mode = %q, %v", i, mode, err)
		}
	}
}

// MarkSynced must not flip a held row to synced.
func TestMarkSyncedIgnoresHeldRows(t *testing.T) {
	store, err := OpenStore(tempDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, _ := store.Reserve(reservedRecord("held"))
	if err := store.MarkSynced([]int64{id}); err != nil {
		t.Fatal(err)
	}
	if err := store.Finalize(id, reservedRecord("held")); err != nil {
		t.Fatalf("held row was consumed by MarkSynced: %v", err)
	}
}
