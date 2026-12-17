package meshclient

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/modelpin"
)

// ModelHold is the caller-facing explanation of why a model is unavailable:
// a job-scoped GPU reservation has evicted the engine that serves it. Until is
// nil when the reservation has no declared end (the normal job-scoped case).
type ModelHold struct {
	JobID string
	Until *time.Time
}

// modelHeldRetryAfterSeconds is the retry hint sent with a held response. A
// reservation is released by a job or by startup reconciliation, so the caller
// should retry rather than treat the unavailable engine as permanently gone.
const modelHeldRetryAfterSeconds = 30

// NewPinnedHandler wraps next (the forwarding Handler) for a lane whose target
// peer, and optionally model, are fixed in node config. The target header is
// always overwritten with the lane's value, whatever the request sent. When a
// model is pinned, a request must name exactly that model: a different, missing,
// duplicated or non-string model is refused before anything is resolved or sent.
func NewPinnedHandler(next http.Handler, target, model string) http.Handler {
	return NewPinnedHandlerWithHold(next, target, model, nil)
}

// ModelHoldFunc reports whether model is currently evicted by a job-scoped
// reservation. It receives the lane's resolved target as well as the model: a
// local reservation only explains an unavailable model when that target is THIS
// node, so a lane forwarding to a different peer must keep forwarding.
type ModelHoldFunc func(target, model string) (ModelHold, bool)

// NewPinnedHandlerWithHold is NewPinnedHandler plus the reservation check. When
// the lane's target and model are held, the lane answers 503 with Retry-After
// and a model_held body and NEVER forwards (the engine is down by design, so
// forwarding would only surface a connection reset). A nil held predicate
// preserves the old behavior.
func NewPinnedHandlerWithHold(next http.Handler, target, model string, held ModelHoldFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(TargetHeader)
		r.Header.Set(TargetHeader, target)
		if r.Method == http.MethodPost && allowedPaths[r.URL.Path] {
			// Read the body when either the lane pins a model or a hold lookup is
			// installed. A pinned lane needs it for the strict equality check; a
			// hold-aware unpinned lane needs the requested model to know which
			// reservation (if any) applies. Reset it for the forwarder unchanged.
			if model != "" || held != nil {
				body, err := readBody(w, r)
				if err != nil {
					writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large or unreadable")
					return
				}
				requested := model
				if model != "" {
					got, ok := requestModel(body)
					if !ok || got != model {
						writeErr(w, http.StatusForbidden, "model_not_permitted", "this endpoint serves one fixed model; name it exactly in \"model\"")
						return
					}
				} else if got, ok := requestModel(body); ok {
					requested = got
				}
				if held != nil && requested != "" {
					if hold, isHeld := held(target, requested); isHeld {
						writeModelHeld(w, hold)
						return
					}
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				r.ContentLength = int64(len(body))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// requestModel is the shared strict reader of a request's "model".
func requestModel(body []byte) (string, bool) { return modelpin.Requested(body) }

func writeModelHeld(w http.ResponseWriter, hold ModelHold) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", strconv.Itoa(modelHeldRetryAfterSeconds))
	w.WriteHeader(http.StatusServiceUnavailable)
	body := struct {
		Type  string     `json:"type"`
		JobID string     `json:"job_id"`
		Until *time.Time `json:"until"`
	}{Type: "model_held", JobID: hold.JobID, Until: hold.Until}
	_ = json.NewEncoder(w).Encode(body)
}
