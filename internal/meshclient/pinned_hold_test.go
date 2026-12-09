package meshclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type recordedForward struct {
	called bool
}

func (f *recordedForward) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	f.called = true
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// TestPinnedHandlerReportsModelHeldUntilRelease covers the caller-facing half
// of the reservation contract: while the lane's model is held, the client port
// answers with a retryable 503 and a machine-readable model_held body instead of
// forwarding into a reset connection. Clearing the hold restores normal
// forwarding without changing the lane's target/model pin.
func TestPinnedHandlerReportsModelHeldUntilRelease(t *testing.T) {
	until := time.Now().Add(2 * time.Minute).UTC().Truncate(time.Second)
	held := true
	next := &recordedForward{}
	h := NewPinnedHandlerWithHold(next, "gpu-peer", "llama3", func(target, model string) (ModelHold, bool) {
		if held && target == "gpu-peer" && model == "llama3" {
			return ModelHold{JobID: "job-1", Until: &until}, true
		}
		return ModelHold{}, false
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"llama3","messages":[]}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("held request status = %d, want 503; body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got == "" || got == "0" {
		t.Errorf("Retry-After = %q, want a positive retry window", got)
	}
	var body struct {
		Type  string     `json:"type"`
		JobID string     `json:"job_id"`
		Until *time.Time `json:"until"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("held body is not JSON: %v (%s)", err, rec.Body.String())
	}
	if body.Type != "model_held" || body.JobID != "job-1" {
		t.Errorf("held body = %+v, want type=model_held job_id=job-1", body)
	}
	if body.Until == nil || !body.Until.Equal(until) {
		t.Errorf("held body until = %v, want %s", body.Until, until)
	}
	if next.called {
		t.Fatal("held request was forwarded to the peer")
	}

	held = false
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"llama3","messages":[]}`)))
	if rec.Code != http.StatusOK || !next.called {
		t.Fatalf("after release status = %d called=%t, want 200 forwarded", rec.Code, next.called)
	}
}
