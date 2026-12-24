package jobs

import (
	"encoding/json"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// With no profile session running, lock_profiles returns an empty list and no
// error, and needs no secret (citadel-cli#2596).
func TestCobrowseSession_LockProfilesWithNoneRunning(t *testing.T) {
	h := NewCobrowseSessionHandlerWithManager(platform.NewCobrowseSessionManager(t.TempDir(), 2))
	for i := 0; i < 2; i++ { // safe to repeat
		out, err := h.Execute(JobContext{}, &nexus.Job{ID: "test", Type: "COBROWSE_SESSION", Payload: map[string]string{
			"action": CobrowseSessionActionLockProfiles,
		}})
		if err != nil {
			t.Fatalf("lock_profiles: %v", err)
		}
		var got struct {
			Stopped []string          `json:"stopped"`
			Failed  []json.RawMessage `json:"failed"`
		}
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatal(err)
		}
		if got.Stopped == nil || len(got.Stopped) != 0 || got.Failed == nil || len(got.Failed) != 0 {
			t.Fatalf("want empty lists, got %s", out)
		}
	}
}

func TestCobrowseSession_EndedStatusCarriesProfileLockedAt(t *testing.T) {
	at := "2026-12-23T10:00:00Z"
	out, err := endedStatusResult("cb-1", platform.EndedSession{Reason: platform.EndedReasonLockAll, At: at, ProfileLockedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["ended_reason"] != "lock_all" || got["profile_locked_at"] != at || got["state"] != "ended" {
		t.Fatalf("bad ended status: %s", out)
	}
	out, _ = endedStatusResult("cb-2", platform.EndedSession{Reason: platform.EndedReasonNodeUpdate, At: at})
	got = nil
	_ = json.Unmarshal(out, &got)
	if _, ok := got["profile_locked_at"]; ok {
		t.Fatalf("profile_locked_at on a non-lock end: %s", out)
	}
}
