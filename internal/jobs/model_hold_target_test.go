package jobs

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/meshclient"
)

// holdForward records whether a lane actually forwarded the request.
type holdForward struct {
	called int
}

func (f *holdForward) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	f.called++
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// TestMeshLaneHoldIsTargetAware covers the review of citadel-cli#2368: the
// local-manifest hold may only answer a lane whose target is THIS node. A lane
// aimed at another peer forwards even when this node has the same model held,
// while a self-targeting lane answers 503/model_held until Release clears the
// external unit's markers and then forwards normally.
func TestMeshLaneHoldIsTargetAware(t *testing.T) {
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	manifest := `node:
  name: test-node
services: []
evictable_external_units:
  - unit: ollama.service
    evicted_by_job: job-1
    evicted_models:
      - llama3
    evicted_until: ` + until.Format(time.RFC3339) + `
`
	h, local := newReservationTestHandlerWithManifest(t, manifest, fullGPUStatus())
	exec := withFakeExternalUnitExec(t)

	// The production adapter shape: a real HeldModel lookup behind the target
	// check, not a fake predicate.
	held := func(target, model string) (meshclient.ModelHold, bool) {
		hold, ok, err := h.HeldModelForTarget(target, model)
		if err != nil || !ok {
			return meshclient.ModelHold{}, false
		}
		return meshclient.ModelHold{JobID: hold.JobID, Until: hold.Until}, true
	}

	body := `{"model":"llama3","messages":[]}`

	t.Run("other peer forwards despite local hold", func(t *testing.T) {
		next := &holdForward{}
		lane := meshclient.NewPinnedHandlerWithHold(next, "other-peer", "llama3", held)
		rec := httptest.NewRecorder()
		lane.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
		if rec.Code != http.StatusOK || next.called != 1 {
			t.Fatalf("other-peer lane status = %d forwarded=%d, want 200 forwarded; body=%s", rec.Code, next.called, rec.Body.String())
		}
	})

	t.Run("self target reports held until release", func(t *testing.T) {
		next := &holdForward{}
		lane := meshclient.NewPinnedHandlerWithHold(next, "test-node", "llama3", held)
		rec := httptest.NewRecorder()
		lane.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("self lane status = %d, want 503; body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got == "" || got == "0" {
			t.Errorf("Retry-After = %q, want a positive retry window", got)
		}
		var heldBody struct {
			Type  string     `json:"type"`
			JobID string     `json:"job_id"`
			Until *time.Time `json:"until"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &heldBody); err != nil {
			t.Fatalf("held body is not JSON: %v (%s)", err, rec.Body.String())
		}
		if heldBody.Type != "model_held" || heldBody.JobID != "job-1" {
			t.Errorf("held body = %+v, want type=model_held job_id=job-1", heldBody)
		}
		if heldBody.Until == nil || !heldBody.Until.Equal(until) {
			t.Errorf("held body until = %v, want %s", heldBody.Until, until)
		}
		if next.called != 0 {
			t.Fatalf("held self lane forwarded %d requests", next.called)
		}

		if _, err := h.Release(testCtx(), "job-1"); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if !equalStrings(exec.actions, []string{"start ollama.service"}) {
			t.Errorf("systemctl actions = %v, want [start ollama.service]", exec.actions)
		}
		if len(local.started) != 0 {
			t.Errorf("external unit restored through the local start path: %v", local.started)
		}
		rec = httptest.NewRecorder()
		lane.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
		if rec.Code != http.StatusOK || next.called != 1 {
			t.Fatalf("self lane after Release status = %d forwarded=%d, want 200 forwarded; body=%s", rec.Code, next.called, rec.Body.String())
		}
	})
}
