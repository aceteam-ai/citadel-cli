package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/usage"
)

// fakeMeter records every Begin/End the gateway makes.
type fakeMeter struct {
	mu       sync.Mutex
	beginErr error
	nilSpan  bool
	calls    []MeshChatCall
	results  []MeshChatResult
}

func (f *fakeMeter) Begin(_ context.Context, c MeshChatCall) (MeshChatSpan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	if f.nilSpan {
		return nil, nil
	}
	f.calls = append(f.calls, c)
	return fakeSpan{f}, nil
}

type fakeSpan struct{ f *fakeMeter }

func (s fakeSpan) End(r MeshChatResult) error {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.results = append(s.f.results, r)
	return nil
}

// meteredGateway serves one engine through the FULL handler chain (gate, then
// route), with a verified same-owner peer, so metering is driven exactly as in
// production.
func meteredGateway(t *testing.T, engineHandler http.HandlerFunc, meter MeshChatMeter) (*Server, *int32) {
	t.Helper()
	var hits int32
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		engineHandler(w, r)
	}))
	t.Cleanup(engine.Close)
	port := portOf(t, engine)
	gw := newChatGateway(func() []ChatUpstream {
		return []ChatUpstream{{Engine: "vllm", Port: port, Models: []string{"qwen-test"}}}
	})
	gw.SetMeshResolver(&borrowAuthResolver{id: sameOwnerID()})
	if meter != nil {
		gw.SetMeshChatMeter(meter)
	}
	return gw, &hits
}

func peerChat(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.RemoteAddr = "100.64.0.9:41000"
	return r
}

const chatBody = `{"model":"qwen-test","messages":[{"role":"user","content":"hi"}]}`

func jsonEngine(usage string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"qwen-test","choices":[{"message":{"content":"ok"}}]`+usage+`}`)
	}
}

func TestMeshChat_PeerCallProducesExactlyOneRecord(t *testing.T) {
	meter := &fakeMeter{}
	gw, _ := meteredGateway(t, jsonEngine(`,"usage":{"prompt_tokens":12,"completion_tokens":30,"total_tokens":42}`), meter)

	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(chatBody))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"content":"ok"`) {
		t.Errorf("response body was altered: %s", rec.Body)
	}
	if len(meter.calls) != 1 || len(meter.results) != 1 {
		t.Fatalf("want exactly one Begin and one End, got %d/%d", len(meter.calls), len(meter.results))
	}
	c, r := meter.calls[0], meter.results[0]
	if c.Caller.StableID != "nodekey:a" || c.Caller.OwnerID != "userid:1" {
		t.Errorf("caller identity not taken from the verified peer: %+v", c.Caller)
	}
	if c.Model != "qwen-test" || c.Path != "/v1/chat/completions" || c.RequestBytes != int64(len(chatBody)) {
		t.Errorf("call fields wrong: %+v", c)
	}
	if r.Engine != "vllm" || !r.Success || r.HTTPStatus != 200 {
		t.Errorf("result wrong: %+v", r)
	}
	if r.PromptTokens != 12 || r.CompletionTokens != 30 || r.TotalTokens != 42 || !r.UsageReported {
		t.Errorf("token counts wrong: %+v", r)
	}
	if r.Streamed || r.ResponseBytes != int64(rec.Body.Len()) {
		t.Errorf("response accounting wrong: %+v (body %d)", r, rec.Body.Len())
	}
}

func TestMeshChat_CompletionsPathIsMeteredToo(t *testing.T) {
	meter := &fakeMeter{}
	gw, _ := meteredGateway(t, jsonEngine(`,"usage":{"prompt_tokens":1,"completion_tokens":2}`), meter)
	req := httptest.NewRequest(http.MethodPost, "/v1/completions", strings.NewReader(`{"model":"qwen-test","prompt":"x"}`))
	req.RemoteAddr = "100.64.0.9:41000"
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, req)
	if len(meter.results) != 1 || meter.calls[0].Path != "/v1/completions" {
		t.Fatalf("completions not metered: %+v", meter.calls)
	}
	if meter.results[0].TotalTokens != 3 {
		t.Errorf("total tokens should be derived when the engine omits it: %+v", meter.results[0])
	}
}

func TestMeshChat_LoopbackCallIsNotMetered(t *testing.T) {
	meter := &fakeMeter{}
	gw, hits := meteredGateway(t, jsonEngine(`,"usage":{"prompt_tokens":1,"completion_tokens":1}`), meter)
	req := peerChat(chatBody)
	req.RemoteAddr = "127.0.0.1:50000"
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || atomic.LoadInt32(hits) != 1 {
		t.Fatalf("loopback call must still be served: %d", rec.Code)
	}
	if len(meter.calls) != 0 || len(meter.results) != 0 {
		t.Fatalf("loopback call produced a usage record: %+v", meter.calls)
	}
}

func TestMeshChat_ForwardingHeaderDoesNotMakeAPeerLoopback(t *testing.T) {
	meter := &fakeMeter{}
	gw, _ := meteredGateway(t, jsonEngine(""), meter)
	req := peerChat(chatBody)
	req.Header.Set("X-Forwarded-For", "127.0.0.1")
	req.Header.Set("X-Real-IP", "127.0.0.1")
	req.Header.Set("Authorization", "Bearer anything")
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, req)
	if len(meter.calls) != 1 {
		t.Fatalf("a spoofed header must not dodge metering, got %d records", len(meter.calls))
	}
}

func TestMeshChat_StreamingTokenCountsFromSSEUsage(t *testing.T) {
	meter := &fakeMeter{}
	// The usage chunk is split across two writes to exercise line reassembly.
	engine := func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, part := range []string{
			"data: {\"model\":\"qwen-test\",\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n",
			"data: {\"model\":\"qwen-test\",\"choices\":[],\"usa",
			"ge\":{\"prompt_tokens\":5,\"completion_tokens\":9,\"total_tokens\":14}}\n\n",
			"data: [DONE]\n\n",
		} {
			_, _ = io.WriteString(w, part)
			fl.Flush()
		}
	}
	gw, _ := meteredGateway(t, engine, meter)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(`{"model":"qwen-test","stream":true,"messages":[]}`))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("stream not passed through: %d %q", rec.Code, rec.Body)
	}
	if len(meter.results) != 1 {
		t.Fatalf("want one record, got %d", len(meter.results))
	}
	r := meter.results[0]
	if !r.Streamed || !r.UsageReported || r.PromptTokens != 5 || r.CompletionTokens != 9 || r.TotalTokens != 14 {
		t.Errorf("streaming usage wrong: %+v", r)
	}
}

func TestMeshChat_NoUsageObjectIsReportedAsUnknownNotZero(t *testing.T) {
	meter := &fakeMeter{}
	gw, _ := meteredGateway(t, jsonEngine(""), meter)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(chatBody))
	if len(meter.results) != 1 || meter.results[0].UsageReported {
		t.Fatalf("a response without usage must be reported as unknown: %+v", meter.results)
	}
}

func TestMeshChat_UsageStoreFailureRefusesTheCallBeforeTheEngineIsContacted(t *testing.T) {
	meter := &fakeMeter{beginErr: errors.New("database is locked")}
	gw, hits := meteredGateway(t, jsonEngine(""), meter)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(chatBody))
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "usage_unavailable") {
		t.Fatalf("want 503 usage_unavailable, got %d %s", rec.Code, rec.Body)
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Fatalf("engine was contacted %d time(s) although usage could not be recorded", got)
	}
	if strings.Contains(rec.Body.String(), "database is locked") {
		t.Errorf("refusal leaks storage detail: %s", rec.Body)
	}
}

func TestMeshChat_NoMeterWiredRefusesPeerCalls(t *testing.T) {
	gw, hits := meteredGateway(t, jsonEngine(""), nil)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(chatBody))
	if rec.Code != http.StatusServiceUnavailable || atomic.LoadInt32(hits) != 0 {
		t.Fatalf("an unmetered peer call must be refused: %d, engine hits %d", rec.Code, atomic.LoadInt32(hits))
	}
	// The same gateway still serves its own loopback callers.
	req := peerChat(chatBody)
	req.RemoteAddr = "127.0.0.1:1"
	rec = httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback call must not need a meter: %d", rec.Code)
	}
}

func TestMeshChat_HandlerReachedWithoutGateIdentityIsRefused(t *testing.T) {
	meter := &fakeMeter{}
	gw, hits := meteredGateway(t, jsonEngine(""), meter)
	rec := httptest.NewRecorder()
	// Straight to the mux: no gate, so no verified identity in the context.
	gw.mux.ServeHTTP(rec, peerChat(chatBody))
	if rec.Code != http.StatusForbidden || atomic.LoadInt32(hits) != 0 || len(meter.calls) != 0 {
		t.Fatalf("non-loopback call without gate identity must be refused: %d", rec.Code)
	}
}

func TestMeshChat_UpstreamFailureIsRecordedAsFailed(t *testing.T) {
	meter := &fakeMeter{}
	engine := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"boom"}`)
	}
	gw, _ := meteredGateway(t, engine, meter)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(chatBody))
	if len(meter.results) != 1 {
		t.Fatalf("want one record, got %d", len(meter.results))
	}
	if r := meter.results[0]; r.Success || r.Err != "http_500" || r.HTTPStatus != 500 {
		t.Errorf("failure not recorded: %+v", r)
	}
}

// A call the node answers locally (no engine, nothing to swap in) writes no row,
// so a peer cannot grow the usage store with calls that cost nothing.
func TestMeshChat_UnknownModelWritesNoRecord(t *testing.T) {
	meter := &fakeMeter{}
	gw, hits := meteredGateway(t, jsonEngine(""), meter)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(`{"model":"nope","messages":[]}`))
	if rec.Code != http.StatusNotFound || atomic.LoadInt32(hits) != 0 {
		t.Fatalf("want 404 without engine contact, got %d", rec.Code)
	}
	if len(meter.calls) != 0 || len(meter.results) != 0 {
		t.Errorf("a locally refused call must not reserve a record: %+v", meter.calls)
	}
}

// A model name past the bound is refused before anything is reserved or stored.
func TestMeshChat_OversizedModelIsRefusedBeforeReserve(t *testing.T) {
	meter := &fakeMeter{}
	gw, hits := meteredGateway(t, jsonEngine(""), meter)
	big := strings.Repeat("m", maxMeshChatModelLen+1)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(`{"model":"`+big+`","messages":[]}`))
	if rec.Code != http.StatusBadRequest || len(meter.calls) != 0 || atomic.LoadInt32(hits) != 0 {
		t.Fatalf("oversized model: status %d, reservations %d, engine hits %d", rec.Code, len(meter.calls), atomic.LoadInt32(hits))
	}
	// Exactly at the bound is still a valid (if unknown) name: refused as 404, not 400.
	rec = httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(`{"model":"`+strings.Repeat("m", maxMeshChatModelLen)+`","messages":[]}`))
	if rec.Code != http.StatusNotFound {
		t.Errorf("model at the bound: %d", rec.Code)
	}
	// A loopback caller is unaffected by the peer bound.
	req := peerChat(`{"model":"` + big + `","messages":[]}`)
	req.RemoteAddr = "127.0.0.1:1"
	rec = httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("loopback: %d", rec.Code)
	}
}

// An installed-but-stopped engine that WOULD be swapped in uses resources, so
// that call is reserved before the swap.
func TestMeshChat_SwapInCallIsReservedBeforeTheSwap(t *testing.T) {
	meter := &fakeMeter{}
	var reservedAtSwap int
	swapper := &fakeModelSwapper{onEnsure: func() { reservedAtSwap = len(meter.calls) }}
	gw := newChatGatewayWithFallback(
		func() []ChatUpstream { return nil },
		func() []ChatUpstream { return []ChatUpstream{{Engine: "vllm", Port: 1, Models: []string{"cold"}}} },
		swapper)
	gw.SetMeshResolver(&borrowAuthResolver{id: sameOwnerID()})
	gw.SetMeshChatMeter(meter)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(`{"model":"cold","messages":[]}`))
	if reservedAtSwap != 1 {
		t.Fatalf("the swap ran with %d reservation(s); it must run after one", reservedAtSwap)
	}
	if len(meter.results) != 1 || meter.results[0].Success {
		t.Errorf("a warming call is one failed record: %+v", meter.results)
	}
}

func TestMeshChat_ZeroUsageObjectIsReportedNotUnknown(t *testing.T) {
	meter := &fakeMeter{}
	gw, _ := meteredGateway(t, jsonEngine(`,"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}`), meter)
	gw.BuildHandler().ServeHTTP(httptest.NewRecorder(), peerChat(chatBody))
	if len(meter.results) != 1 || !meter.results[0].UsageReported {
		t.Fatalf("an all-zero usage object is a report of zero, not unknown: %+v", meter.results)
	}
}

// Informational 1xx responses are not the call's status.
func TestMeterWriterIgnoresInformationalResponses(t *testing.T) {
	rec := &informationalWriter{header: http.Header{}}
	mw := &meterWriter{ResponseWriter: rec}
	mw.WriteHeader(http.StatusEarlyHints)
	mw.Header().Set("Content-Type", "text/event-stream")
	mw.WriteHeader(http.StatusOK)
	_, _ = mw.Write([]byte("data: {\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":3}}\n\n"))
	if len(rec.codes) != 2 || rec.codes[0] != 103 || rec.codes[1] != 200 {
		t.Errorf("1xx must still be forwarded to the caller: %v", rec.codes)
	}
	if mw.status != 200 || !mw.sse || !mw.haveUsage || mw.usage.PromptTokens != 2 {
		t.Fatalf("1xx latched the response: status %d sse %v usage %+v", mw.status, mw.sse, mw.usage)
	}
}

// informationalWriter records every status code it is given, including 1xx,
// which httptest.ResponseRecorder does not model.
type informationalWriter struct {
	header http.Header
	codes  []int
	body   strings.Builder
}

func (w *informationalWriter) Header() http.Header { return w.header }
func (w *informationalWriter) WriteHeader(c int)   { w.codes = append(w.codes, c) }
func (w *informationalWriter) Write(b []byte) (int, error) {
	return w.body.Write(b)
}

func TestMeterWriterFlushReachesTheClient(t *testing.T) {
	rec := httptest.NewRecorder()
	mw := &meterWriter{ResponseWriter: rec}
	mw.Flush()
	if !rec.Flushed {
		t.Fatal("Flush was swallowed: streamed chunks would be held back from the caller")
	}
}

func TestMeterWriterBoundsWhatItBuffers(t *testing.T) {
	// Non-streaming: a body past the bound is passed through, not buffered.
	rec := httptest.NewRecorder()
	mw := &meterWriter{ResponseWriter: rec}
	mw.Header().Set("Content-Type", "application/json")
	chunk := make([]byte, 1<<20)
	for i := 0; i <= maxMeterJSONBody/len(chunk); i++ {
		_, _ = mw.Write(chunk)
	}
	if !mw.jsonOverrun || mw.jsonBuf.Len() != 0 {
		t.Errorf("JSON buffer not bounded: overrun=%v len=%d", mw.jsonOverrun, mw.jsonBuf.Len())
	}
	if rec.Body.Len() != (maxMeterJSONBody/len(chunk)+1)*len(chunk) {
		t.Errorf("the response must still reach the caller in full, got %d bytes", rec.Body.Len())
	}

	// Streaming: one line without a newline past the bound is dropped, not held.
	rec = httptest.NewRecorder()
	mw = &meterWriter{ResponseWriter: rec}
	mw.Header().Set("Content-Type", "text/event-stream")
	_, _ = mw.Write(make([]byte, maxMeterSSELine+1))
	if len(mw.line) != 0 {
		t.Errorf("an oversized SSE line was retained (%d bytes)", len(mw.line))
	}
}

// Many peer calls at once through the real handler chain and a real usage store:
// none may be refused for a database lock, and each yields exactly one record.
func TestMeshChat_ConcurrentPeerCallsAreAllServedAndRecorded(t *testing.T) {
	store, err := usage.OpenStore(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	gw, hits := meteredGateway(t, jsonEngine(`,"usage":{"prompt_tokens":1,"completion_tokens":1}`), storeMeter{store})

	const concurrency, rounds = 8, 6
	var mu sync.Mutex
	codes := map[int]int{}
	for r := 0; r < rounds; r++ {
		var wg sync.WaitGroup
		for i := 0; i < concurrency; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec := httptest.NewRecorder()
				gw.BuildHandler().ServeHTTP(rec, peerChat(chatBody))
				mu.Lock()
				codes[rec.Code]++
				mu.Unlock()
			}()
		}
		wg.Wait()
	}
	total := concurrency * rounds
	if codes[200] != total {
		t.Fatalf("concurrent calls were refused: %v", codes)
	}
	if got := atomic.LoadInt32(hits); int(got) != total {
		t.Errorf("engine saw %d requests, want %d", got, total)
	}
	recs, err := store.QueryUnsynced(total + 10)
	if err != nil || len(recs) != total {
		t.Fatalf("want %d records, got %d (%v)", total, len(recs), err)
	}
	for _, r := range recs {
		if r.Status != "success" || r.CallerStableID != "nodekey:a" || r.TotalTokens != 2 {
			t.Fatalf("bad record: %+v", r)
		}
	}
}

// storeMeter is a minimal usage.Store-backed MeshChatMeter for the concurrency test.
type storeMeter struct{ store *usage.Store }

func (m storeMeter) Begin(_ context.Context, c MeshChatCall) (MeshChatSpan, error) {
	now := time.Now()
	id, err := randomID()
	if err != nil {
		return nil, err
	}
	rec := usage.UsageRecord{
		JobID: id, JobType: "mesh_chat", Model: c.Model, Status: "pending",
		StartedAt: now, CompletedAt: now,
		CallerStableID: c.Caller.StableID, CallerOwnerID: c.Caller.OwnerID,
	}
	row, err := m.store.Reserve(rec)
	if err != nil {
		return nil, err
	}
	return storeSpan{m.store, row, rec}, nil
}

type storeSpan struct {
	store *usage.Store
	row   int64
	rec   usage.UsageRecord
}

func (s storeSpan) End(r MeshChatResult) error {
	s.rec.Status = "failed"
	if r.Success {
		s.rec.Status = "success"
	}
	s.rec.TotalTokens = r.TotalTokens
	s.rec.CompletedAt = time.Now()
	return s.store.Finalize(s.row, s.rec)
}

func randomID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func TestMeshChat_CompressionRequestIsNotForwardedSoUsageStaysReadable(t *testing.T) {
	meter := &fakeMeter{}
	var sawEncoding string
	engine := func(w http.ResponseWriter, r *http.Request) {
		sawEncoding = r.Header.Get("Accept-Encoding")
		jsonEngine(`,"usage":{"prompt_tokens":1,"completion_tokens":1}`)(w, r)
	}
	gw, _ := meteredGateway(t, engine, meter)
	req := peerChat(chatBody)
	req.Header.Set("Accept-Encoding", "br")
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, req)
	if strings.Contains(sawEncoding, "br") {
		t.Errorf("caller's Accept-Encoding reached the engine: %q", sawEncoding)
	}
	if len(meter.results) != 1 || !meter.results[0].UsageReported {
		t.Errorf("usage not read: %+v", meter.results)
	}
}

// A metered call that never gets an answer from its engine ends at the handler
// deadline and its record is finalized by the handler, rather than staying held
// for the sweep to release as interrupted.
func TestMeshChat_HandlerDeadlineEndsAStuckCallAndFinalizesItsRecord(t *testing.T) {
	meter := &fakeMeter{}
	unblock := make(chan struct{})
	engine := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
	}
	gw, hits := meteredGateway(t, engine, meter)
	// Registered after the engine server's own cleanup, so it runs first and
	// lets a still-blocked engine handler return before the server closes.
	t.Cleanup(func() { close(unblock) })
	gw.meshChatDeadline = 200 * time.Millisecond

	start := time.Now()
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(chatBody))
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("stuck call ran %v, want it cut at the deadline", took)
	}
	if atomic.LoadInt32(hits) != 1 {
		t.Fatalf("engine hit %d times, want 1", atomic.LoadInt32(hits))
	}
	if len(meter.results) != 1 {
		t.Fatalf("want one finalized record, got %d", len(meter.results))
	}
	if r := meter.results[0]; r.Success || r.Err != "deadline_exceeded" {
		t.Errorf("deadline not recorded: %+v", r)
	}
}

func TestMeshChatHandlerDeadlineIsBounded(t *testing.T) {
	if MeshChatHandlerDeadline <= 0 || MeshChatHandlerDeadline > 12*time.Minute {
		t.Fatalf("MeshChatHandlerDeadline = %v", MeshChatHandlerDeadline)
	}
}

func TestMeshChatModelLengthBoundValue(t *testing.T) {
	if maxMeshChatModelLen != 256 {
		t.Fatalf("maxMeshChatModelLen = %d, want 256", maxMeshChatModelLen)
	}
}

// A meter that returns (nil, nil) violates the Begin contract; the handler must
// still refuse the call rather than serve it with no span to end.
func TestMeshChat_NilSpanWithNoErrorDoesNotServe(t *testing.T) {
	meter := &fakeMeter{nilSpan: true}
	gw, hits := meteredGateway(t, jsonEngine(""), meter)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(chatBody))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, want 503 for a nil span", rec.Code)
	}
	if got := atomic.LoadInt32(hits); got != 0 {
		t.Fatalf("engine was contacted %d time(s) with no reservation", got)
	}
}

// The installed-model lister is memoized per metered call: the admission
// pre-check and the swap resolution must see one answer, not two.
func TestMeshChat_InstalledListerIsConsultedOncePerMeteredCall(t *testing.T) {
	engine := httptest.NewServer(jsonEngine(`,"usage":{"prompt_tokens":1,"completion_tokens":1}`))
	t.Cleanup(engine.Close)
	port := portOf(t, engine)

	var consulted int32
	installed := func() []ChatUpstream {
		atomic.AddInt32(&consulted, 1)
		return []ChatUpstream{{Engine: "vllm", Port: port, Models: []string{"cold"}}}
	}
	swapper := &fakeModelSwapper{outcome: SwapOutcome{Ready: true}}
	gw := newChatGatewayWithFallback(func() []ChatUpstream { return nil }, installed, swapper)
	gw.SetMeshResolver(&borrowAuthResolver{id: sameOwnerID()})
	meter := &fakeMeter{}
	gw.SetMeshChatMeter(meter)

	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(`{"model":"cold","messages":[]}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := atomic.LoadInt32(&consulted); got != 1 {
		t.Fatalf("installed lister consulted %d times for one metered call, want 1", got)
	}
	if len(meter.calls) != 1 || len(meter.results) != 1 {
		t.Fatalf("want one reservation and result, got %d/%d", len(meter.calls), len(meter.results))
	}
}
