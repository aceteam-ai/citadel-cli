package gateway

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

func batchBorrowReq(body string) *http.Request {
	r := borrowReq(http.MethodPost, "/borrow/embedding/v1/embeddings", body)
	r.Header.Set(serviceborrow.HeaderJobID, "job.1")
	r.Header.Set(serviceborrow.HeaderPriority, serviceborrow.PriorityBatch)
	return r
}

// A batch borrow while interactive work is in flight is shed before the
// receipt preflight and the upstream: 429, Retry-After, queue depth, no
// receipt, no upstream hit.
func TestBatchShed_Borrow_ShedWhileInteractiveInFlight(t *testing.T) {
	up := newUpstreamStub(t, 200, `{"data":[]}`)
	var calls []recordCall
	cfg := baseCfg(up, &calls)
	preflights := 0
	cfg.Preflight = func() error { preflights++; return nil }
	gw := borrowTestServer(t, &borrowAuthResolver{id: sameOwnerID()}, cfg)

	gw.computeLoad.interactive.Add(1)
	rec := httptest.NewRecorder()
	gw.mux.ServeHTTP(rec, batchBorrowReq(`{"input":["x"]}`))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" || rec.Header().Get(serviceborrow.HeaderQueueDepth) != "1" {
		t.Fatalf("shed headers: Retry-After=%q depth=%q", rec.Header().Get("Retry-After"), rec.Header().Get(serviceborrow.HeaderQueueDepth))
	}
	if up.hits != 0 || preflights != 0 || len(calls) != 0 {
		t.Fatalf("shed call reached upstream=%d preflight=%d record=%d", up.hits, preflights, len(calls))
	}
	if got := gw.computeLoad.batch.Load(); got != 0 {
		t.Fatalf("batch gauge = %d after shed, want 0", got)
	}

	// Once interactive work drains, the same batch call is served.
	gw.computeLoad.interactive.Add(-1)
	rec = httptest.NewRecorder()
	gw.mux.ServeHTTP(rec, batchBorrowReq(`{"input":["x"]}`))
	if rec.Code != http.StatusOK || up.hits != 1 || len(calls) != 1 {
		t.Fatalf("idle batch call: status=%d hits=%d records=%d", rec.Code, up.hits, len(calls))
	}
	if rec.Header().Get(serviceborrow.HeaderQueueDepth) != "0" {
		t.Fatalf("admitted batch depth = %q, want 0", rec.Header().Get(serviceborrow.HeaderQueueDepth))
	}
	if gw.computeLoad.batch.Load() != 0 || gw.computeLoad.interactive.Load() != 0 {
		t.Fatal("gauges not released after the call")
	}
}

// The batch in-flight cap sheds a second concurrent batch call.
func TestBatchShed_Borrow_BatchCap(t *testing.T) {
	up := newUpstreamStub(t, 200, `{}`)
	gw := borrowTestServer(t, &borrowAuthResolver{id: sameOwnerID()}, baseCfg(up, nil))
	gw.computeLoad.batch.Add(batchMaxInFlight)
	rec := httptest.NewRecorder()
	gw.mux.ServeHTTP(rec, batchBorrowReq(`{}`))
	if rec.Code != http.StatusTooManyRequests || up.hits != 0 {
		t.Fatalf("over-cap batch: status=%d hits=%d, want 429 and no upstream", rec.Code, up.hits)
	}
}

// Unmarked (interactive) work is never shed, even while batch work runs.
func TestBatchShed_InteractiveNeverShed(t *testing.T) {
	up := newUpstreamStub(t, 200, `{}`)
	gw := borrowTestServer(t, &borrowAuthResolver{id: sameOwnerID()}, baseCfg(up, nil))
	gw.computeLoad.batch.Add(batchMaxInFlight)
	gw.computeLoad.interactive.Add(3)
	r := borrowReq(http.MethodPost, "/borrow/embedding/v1/embeddings", `{}`)
	r.Header.Set(serviceborrow.HeaderJobID, "job.2")
	rec := httptest.NewRecorder()
	gw.mux.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || up.hits != 1 {
		t.Fatalf("interactive call: status=%d hits=%d, want 200 served", rec.Code, up.hits)
	}
	if rec.Header().Get(serviceborrow.HeaderQueueDepth) != "" {
		t.Fatal("an unmarked call must be answered exactly as before (no queue-depth header)")
	}
}

// A foreign peer is refused by the gate before the class check (no 429 that
// would reveal load to it).
func TestBatchShed_Borrow_GateRunsFirst(t *testing.T) {
	up := newUpstreamStub(t, 200, `{}`)
	foreign := &MeshPeerIdentity{NodeName: "x", LoginName: "y", StableID: "s", OwnerID: "other", SameOwner: false}
	gw := borrowTestServer(t, &borrowAuthResolver{id: foreign}, baseCfg(up, nil))
	gw.computeLoad.interactive.Add(1)
	rec := httptest.NewRecorder()
	gw.mux.ServeHTTP(rec, batchBorrowReq(`{}`))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign batch call: status=%d, want 403", rec.Code)
	}
}

// A batch chat call is shed before the body is used, a usage row is reserved
// or an engine is contacted.
func TestBatchShed_Chat_ShedWhileInteractiveInFlight(t *testing.T) {
	var engineHits atomic.Int64
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		engineHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	defer engine.Close()
	port := portOf(t, engine)
	gw := newChatGateway(func() []ChatUpstream {
		return []ChatUpstream{{Engine: "llamacpp", Port: port, Models: []string{"m1"}}}
	})
	gw.computeLoad.interactive.Add(1)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[]}`))
	req.Header.Set(serviceborrow.HeaderPriority, serviceborrow.PriorityBatch)
	w := httptest.NewRecorder()
	serveLoopback(gw, w, req)
	if w.Code != http.StatusTooManyRequests || engineHits.Load() != 0 {
		t.Fatalf("shed chat: status=%d engine hits=%d", w.Code, engineHits.Load())
	}

	gw.computeLoad.interactive.Add(-1)
	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m1","messages":[]}`))
	req.Header.Set(serviceborrow.HeaderPriority, serviceborrow.PriorityBatch)
	w = httptest.NewRecorder()
	serveLoopback(gw, w, req)
	if w.Code != http.StatusOK || engineHits.Load() != 1 {
		t.Fatalf("idle batch chat: status=%d engine hits=%d", w.Code, engineHits.Load())
	}
}

// A batch chat call never swaps a stopped model in (no model load for batch
// work); the same call unmarked still does.
func TestBatchShed_Chat_BatchNeverSwapsModelIn(t *testing.T) {
	swapper := &fakeModelSwapper{outcome: SwapOutcome{Ready: false}}
	gw := newChatGatewayWithFallback(
		func() []ChatUpstream { return nil },
		func() []ChatUpstream {
			return []ChatUpstream{{Engine: "vllm", Port: 1, Models: []string{"stopped-model"}}}
		},
		swapper,
	)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"stopped-model"}`))
	req.Header.Set(serviceborrow.HeaderPriority, serviceborrow.PriorityBatch)
	w := httptest.NewRecorder()
	serveLoopback(gw, w, req)
	if w.Code != http.StatusNotFound || len(swapper.calls) != 0 {
		t.Fatalf("batch call for a stopped model: status=%d swaps=%v, want 404 and no swap", w.Code, swapper.calls)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"stopped-model"}`))
	w = httptest.NewRecorder()
	serveLoopback(gw, w, req)
	if len(swapper.calls) != 1 {
		t.Fatalf("interactive call should still use the swap fallback, swaps=%v", swapper.calls)
	}
}

// The serving path never logs request or response bodies.
func TestBorrowServe_LogsNoBodies(t *testing.T) {
	const reqSentinel = "REQ-SENTINEL-4d1c"
	const respSentinel = "RESP-SENTINEL-9a7e"
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	for _, status := range []int{200, 500} {
		up := newUpstreamStub(t, status, `{"echo":"`+respSentinel+`"}`)
		gw := borrowTestServer(t, &borrowAuthResolver{id: sameOwnerID()}, baseCfg(up, nil))
		h := gw.BuildHandler()
		for _, batch := range []bool{false, true} {
			r := borrowReq(http.MethodPost, "/borrow/embedding/v1/embeddings", `{"input":["`+reqSentinel+`"]}`)
			r.Header.Set(serviceborrow.HeaderJobID, "job.3")
			if batch {
				r.Header.Set(serviceborrow.HeaderPriority, serviceborrow.PriorityBatch)
			}
			h.ServeHTTP(httptest.NewRecorder(), r)
		}
	}
	if strings.Contains(buf.String(), reqSentinel) || strings.Contains(buf.String(), respSentinel) {
		t.Fatalf("serving log carries a body:\n%s", buf.String())
	}
}

// The chat route never logs request or response bodies, on success or when
// the engine is down.
func TestChatRoute_LogsNoBodies(t *testing.T) {
	const reqSentinel = "REQ-SENTINEL-77b2"
	const respSentinel = "RESP-SENTINEL-1f0c"
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"` + respSentinel + `"}}]}`))
	}))
	port := portOf(t, engine)
	gw := newChatGateway(func() []ChatUpstream {
		return []ChatUpstream{{Engine: "llamacpp", Port: port, Models: []string{"m1"}}}
	})
	h := gw.BuildHandler()
	send := func() int {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":"`+reqSentinel+`"}]}`))
		req.RemoteAddr = "127.0.0.1:40000"
		req.Header.Set(serviceborrow.HeaderPriority, serviceborrow.PriorityBatch)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if code := send(); code != http.StatusOK {
		t.Fatalf("chat through the full chain: status %d, want 200", code)
	}
	engine.Close()
	if code := send(); code != http.StatusBadGateway {
		t.Fatalf("chat with the engine down: status %d, want 502", code)
	}
	if strings.Contains(buf.String(), reqSentinel) || strings.Contains(buf.String(), respSentinel) {
		t.Fatalf("chat log carries a body:\n%s", buf.String())
	}
}

// The busy probe (the worker's in-flight jobs in production) sheds batch work
// and leaves unmarked work alone.
func TestBatchShed_BusyProbe(t *testing.T) {
	up := newUpstreamStub(t, 200, `{}`)
	gw := borrowTestServer(t, &borrowAuthResolver{id: sameOwnerID()}, baseCfg(up, nil))
	busy := true
	gw.SetBatchBusyProbe(func() bool { return busy })
	rec := httptest.NewRecorder()
	gw.mux.ServeHTTP(rec, batchBorrowReq(`{}`))
	if rec.Code != http.StatusTooManyRequests || up.hits != 0 {
		t.Fatalf("batch while worker busy: status=%d hits=%d", rec.Code, up.hits)
	}
	r := borrowReq(http.MethodPost, "/borrow/embedding/v1/embeddings", `{}`)
	r.Header.Set(serviceborrow.HeaderJobID, "job.4")
	rec = httptest.NewRecorder()
	gw.mux.ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("interactive while worker busy: status=%d, want 200", rec.Code)
	}
	busy = false
	rec = httptest.NewRecorder()
	gw.mux.ServeHTTP(rec, batchBorrowReq(`{}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("batch with worker idle: status=%d, want 200", rec.Code)
	}
}

// The gauges return to zero after every outcome, so a leak can never shed
// batch work for good.
func TestBatchShed_GaugesReleasedOnEveryPath(t *testing.T) {
	check := func(t *testing.T, gw *Server, what string) {
		t.Helper()
		if i, b := gw.computeLoad.interactive.Load(), gw.computeLoad.batch.Load(); i != 0 || b != 0 {
			t.Fatalf("%s: gauges interactive=%d batch=%d, want 0", what, i, b)
		}
	}
	for _, batch := range []bool{false, true} {
		mark := func(r *http.Request) *http.Request {
			if batch {
				r.Header.Set(serviceborrow.HeaderPriority, serviceborrow.PriorityBatch)
			}
			return r
		}
		// Borrow: upstream error, preflight failure, record failure, bad job id.
		up := newUpstreamStub(t, 500, `{}`)
		cfg := baseCfg(up, nil)
		gw := borrowTestServer(t, &borrowAuthResolver{id: sameOwnerID()}, cfg)
		r := mark(borrowReq(http.MethodPost, "/borrow/embedding/v1/embeddings", `{}`))
		r.Header.Set(serviceborrow.HeaderJobID, "job.5")
		gw.mux.ServeHTTP(httptest.NewRecorder(), r)
		check(t, gw, "borrow upstream 500")

		cfg.Preflight = func() error { return http.ErrAbortHandler }
		r = mark(borrowReq(http.MethodPost, "/borrow/embedding/v1/embeddings", `{}`))
		r.Header.Set(serviceborrow.HeaderJobID, "job.6")
		gw.mux.ServeHTTP(httptest.NewRecorder(), r)
		check(t, gw, "borrow preflight failure")

		gw.mux.ServeHTTP(httptest.NewRecorder(), mark(borrowReq(http.MethodPost, "/borrow/embedding/v1/embeddings", `{}`)))
		check(t, gw, "borrow missing job id")

		// Chat: unknown model, engine down.
		engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		port := portOf(t, engine)
		engine.Close()
		cgw := newChatGateway(func() []ChatUpstream {
			return []ChatUpstream{{Engine: "llamacpp", Port: port, Models: []string{"m1"}}}
		})
		for _, body := range []string{`{"model":"nope"}`, `{"model":"m1"}`} {
			w := httptest.NewRecorder()
			serveLoopback(cgw, w, mark(httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))))
			if w.Code == http.StatusOK {
				t.Fatalf("chat %s unexpectedly succeeded", body)
			}
			check(t, cgw, "chat "+body)
		}
	}
}
