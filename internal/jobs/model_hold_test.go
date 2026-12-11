package jobs

import (
	"testing"
	"time"
)

// TestHeldModelReadsServiceAndExternalUnitMarkers covers the read side of the
// caller-facing hold (citadel-cli#2368): a managed-service tag and an external
// unit tag both make their recorded models held, an unrelated or empty model is
// never held, and Release clears both markers so the models stop being held.
func TestHeldModelReadsServiceAndExternalUnitMarkers(t *testing.T) {
	const manifest = `node:
  name: test-node
services:
  - name: managed-engine
    evicted_by_job: job-managed
    evicted_prior_status: running
    evicted_models:
      - llama3
    evicted_until: 2030-01-02T03:04:05Z
evictable_external_units:
  - unit: ollama.service
    evicted_by_job: job-external
    evicted_models:
      - qwen2.5
    evicted_until: 2031-02-03T04:05:06Z
`
	exec := withFakeExternalUnitExec(t)
	h, local := newReservationTestHandlerWithManifest(t, manifest, fullGPUStatus())

	managedUntil, err := time.Parse(time.RFC3339, "2030-01-02T03:04:05Z")
	if err != nil {
		t.Fatal(err)
	}
	externalUntil, err := time.Parse(time.RFC3339, "2031-02-03T04:05:06Z")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		model     string
		wantHeld  bool
		wantJobID string
		wantUntil *time.Time
	}{
		{"managed service tag", "llama3", true, "job-managed", &managedUntil},
		{"external unit tag", "qwen2.5", true, "job-external", &externalUntil},
		{"non-matching model", "mistral", false, "", nil},
		{"empty model", "", false, "", nil},
		{"blank model", "   ", false, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hold, held, err := h.HeldModel(tc.model)
			if err != nil {
				t.Fatalf("HeldModel(%q): %v", tc.model, err)
			}
			if held != tc.wantHeld {
				t.Fatalf("HeldModel(%q) held = %t, want %t (hold=%+v)", tc.model, held, tc.wantHeld, hold)
			}
			if !tc.wantHeld {
				return
			}
			if hold.JobID != tc.wantJobID {
				t.Errorf("JobID = %q, want %q", hold.JobID, tc.wantJobID)
			}
			if tc.wantUntil == nil || hold.Until == nil || !hold.Until.Equal(*tc.wantUntil) {
				t.Errorf("Until = %v, want %v", hold.Until, tc.wantUntil)
			}
		})
	}

	for _, jobID := range []string{"job-managed", "job-external"} {
		if _, err := h.Release(testCtx(), jobID); err != nil {
			t.Fatalf("Release(%s): %v", jobID, err)
		}
	}
	if len(local.started) != 1 || local.started[0] != "managed-engine" {
		t.Errorf("Release started %v, want [managed-engine]", local.started)
	}
	if !equalStrings(exec.actions, []string{"start ollama.service"}) {
		t.Errorf("systemctl actions = %v, want [start ollama.service]", exec.actions)
	}
	for _, model := range []string{"llama3", "qwen2.5"} {
		hold, held, err := h.HeldModel(model)
		if err != nil {
			t.Fatalf("HeldModel(%q) after Release: %v", model, err)
		}
		if held {
			t.Errorf("HeldModel(%q) still held after Release: %+v", model, hold)
		}
	}
}
