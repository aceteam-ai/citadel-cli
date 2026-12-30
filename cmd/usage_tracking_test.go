package cmd

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/usage"
)

// TestControlCenterUsageSyncerExitsBeforeStoreCloses pins citadel-cli#2130:
// Close on the control-center usage tracking cancels the syncer, waits for its
// final drain to finish publishing and marking the record, and only then
// closes the store. The worker context is never cancelled here, so the drain
// can only run because Close stopped the syncer's own child context.
func TestControlCenterUsageSyncerExitsBeforeStoreCloses(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "usage.db")
	var mu sync.Mutex
	var published []string
	publish := func(_ context.Context, rs []usage.UsageRecord) error {
		// Hold the drain open so a store closed underneath it would fail the
		// MarkSynced that follows.
		time.Sleep(50 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		for _, r := range rs {
			published = append(published, r.JobID)
		}
		return nil
	}
	tracking, err := openControlCenterUsage(context.Background(), dbPath, publish, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := tracking.store.Insert(usage.UsageRecord{JobID: "job-drain", JobType: "llm_inference", Status: "success", StartedAt: now, CompletedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := tracking.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	mu.Lock()
	got := append([]string(nil), published...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "job-drain" {
		t.Fatalf("final drain published %v, want [job-drain] before Close returned", got)
	}
	reopened, err := usage.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if left, err := reopened.QueryUnsynced(10); err != nil || len(left) != 0 {
		t.Fatalf("record not marked synced before the store closed: %v (err %v)", left, err)
	}
}

// TestUsageTrackingCloseWithoutSyncer closes a store that never started a
// syncer (no publish target).
func TestUsageTrackingCloseWithoutSyncer(t *testing.T) {
	tracking, err := openControlCenterUsage(context.Background(), filepath.Join(t.TempDir(), "usage.db"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tracking.Close(); err != nil {
		t.Fatal(err)
	}
}
