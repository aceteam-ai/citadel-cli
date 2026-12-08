package cmd

import (
	"path/filepath"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/usage"
)

// TestControlCenterJobRecordFnPersistsServingNodeID pins the citadel-cli#1645
// fix: the control-center worker must insert usage records (not discard them)
// and stamp the serving node id it publishes, so the platform can correlate the
// signed receipts with the node that served the job.
func TestControlCenterJobRecordFnPersistsServingNodeID(t *testing.T) {
	store, err := usage.OpenStore(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatalf("open usage store: %v", err)
	}
	defer store.Close()

	recording := controlCenterJobRecordFn(store, "serving-node", nil)
	recording(usage.UsageRecord{JobID: "job-1", JobType: "llm_inference", NodeID: "must-be-replaced"})

	records, err := store.QueryUnsynced(10)
	if err != nil {
		t.Fatalf("query usage records: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("persisted %d usage records, want 1", len(records))
	}
	if got := records[0].NodeID; got != "serving-node" {
		t.Fatalf("usage record node_id = %q, want serving-node", got)
	}
	if got := records[0].JobID; got != "job-1" {
		t.Fatalf("usage record job_id = %q, want job-1", got)
	}
}
