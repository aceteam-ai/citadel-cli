package usage

import (
	"context"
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

// A crash between Reserve and Finalize must still yield one visible record.
func TestReleaseHeldPublishesInterruptedCalls(t *testing.T) {
	store, err := OpenStore(tempDBPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.Reserve(reservedRecord("crashed")); err != nil {
		t.Fatal(err)
	}
	n, err := store.ReleaseHeld(time.Now())
	if err != nil || n != 1 {
		t.Fatalf("ReleaseHeld = %d, %v; want 1", n, err)
	}
	got, _ := store.QueryUnsynced(10)
	var found bool
	for _, r := range got {
		if r.JobID == "crashed" {
			found = true
			if r.Status != "failed" || r.ErrorMessage != "interrupted" || r.CallerStableID != "node-stable-1" {
				t.Errorf("interrupted record malformed: %+v", r)
			}
		}
	}
	if !found {
		t.Fatalf("interrupted reservation not released: %+v", got)
	}
	if n, _ := store.ReleaseHeld(time.Now()); n != 0 {
		t.Errorf("second ReleaseHeld released %d rows", n)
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
