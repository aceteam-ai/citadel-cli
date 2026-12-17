// internal/gateway/batch_shed.go
//
// Batch-class load shedding for the peer compute routes (aceteam#16045 S5).
//
// A same-owner peer that runs background work (index backfill, digests) marks
// its requests with serviceborrow.HeaderPriority: batch. The gateway serves
// such a request only when nothing else is in flight on the compute routes
// (/borrow/ POSTs and /v1/chat/completions, /v1/completions) and the batch
// in-flight cap is not reached. Otherwise it answers 429 with Retry-After and
// serviceborrow.HeaderQueueDepth, before any usage reservation, receipt
// preflight, model swap or upstream dial, so a shed call leaves no trace and
// never loads a model.
//
// A batch chat call is also never allowed to swap a stopped model in: it is
// served only by a model that is already running (no model load for batch
// work), and otherwise gets the usual 404 model_not_found.
//
// An unmarked request is served exactly as before. It is counted as
// interactive, and while one is in flight every new batch request is shed, so
// batch work can never starve interactive work on this gateway. A batch call
// that is already running is not preempted; the cap keeps that to one call.
//
// The gauge covers work routed through this gateway. Work that bypasses it (a
// platform-dispatched job running on the worker) is covered by the optional
// busy probe (SetBatchBusyProbe): while it reports busy, batch work is shed
// too. cmd wires it to the worker's in-flight job count.
package gateway

import (
	"net/http"
	"strconv"
	"sync/atomic"

	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

const (
	// batchMaxInFlight is how many batch-class calls may run at once.
	batchMaxInFlight = 1
	// batchShedRetryAfterSeconds is the Retry-After hint on a shed response. The
	// caller adds jitter and its own exponential growth on top.
	batchShedRetryAfterSeconds = 5
)

// computeLoad counts in-flight calls on the compute routes by class.
type computeLoad struct {
	interactive atomic.Int64
	batch       atomic.Int64
}

// admitComputeClass admits r into its class or sheds it. On admission it
// returns a release func the caller must defer, reports whether r is batch
// class, and (for batch) sets HeaderQueueDepth to the number of OTHER calls in
// flight. On shed it has written a 429 and returns ok=false.
func (s *Server) admitComputeClass(w http.ResponseWriter, r *http.Request) (release func(), batch, ok bool) {
	l := &s.computeLoad
	if !serviceborrow.IsBatchPriority(r.Header.Get(serviceborrow.HeaderPriority)) {
		l.interactive.Add(1)
		return func() { l.interactive.Add(-1) }, false, true
	}
	s.mu.RLock()
	probe := s.batchBusy
	s.mu.RUnlock()
	n := l.batch.Add(1)
	interactive := l.interactive.Load()
	others := interactive + n - 1
	if interactive > 0 || n > batchMaxInFlight || (probe != nil && probe()) {
		l.batch.Add(-1)
		writeBatchShed(w, others)
		return nil, true, false
	}
	w.Header().Set(serviceborrow.HeaderQueueDepth, strconv.FormatInt(others, 10))
	return func() { l.batch.Add(-1) }, true, true
}

// SetBatchBusyProbe wires a probe for load this gateway does not route (for
// example the worker's in-flight jobs). While it returns true every new
// batch-class call is shed. nil (the default) means the gateway's own gauge
// alone decides. Safe to call at any time.
func (s *Server) SetBatchBusyProbe(busy func() bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batchBusy = busy
}

// writeBatchShed writes the shed response. The body names no request content.
func writeBatchShed(w http.ResponseWriter, depth int64) {
	if depth < 0 {
		depth = 0
	}
	w.Header().Set("Retry-After", strconv.Itoa(batchShedRetryAfterSeconds))
	w.Header().Set(serviceborrow.HeaderQueueDepth, strconv.FormatInt(depth, 10))
	writeChatError(w, http.StatusTooManyRequests, "batch_shed", "batch-class request shed: this node is busy with other work; retry later")
}
