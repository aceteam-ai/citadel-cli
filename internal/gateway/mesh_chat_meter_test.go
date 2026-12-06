package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// fakeMeter records every Begin/End the gateway makes.
type fakeMeter struct {
	mu       sync.Mutex
	beginErr error
	calls    []MeshChatCall
	results  []MeshChatResult
}

func (f *fakeMeter) Begin(_ context.Context, c MeshChatCall) (MeshChatSpan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.beginErr != nil {
		return nil, f.beginErr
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

func TestMeshChat_UnknownModelStillYieldsOneRecord(t *testing.T) {
	meter := &fakeMeter{}
	gw, hits := meteredGateway(t, jsonEngine(""), meter)
	rec := httptest.NewRecorder()
	gw.BuildHandler().ServeHTTP(rec, peerChat(`{"model":"nope","messages":[]}`))
	if rec.Code != http.StatusNotFound || atomic.LoadInt32(hits) != 0 {
		t.Fatalf("want 404 without engine contact, got %d", rec.Code)
	}
	if len(meter.results) != 1 || meter.results[0].Success || meter.results[0].Engine != "" {
		t.Errorf("a refused-by-resolution call must still be one failed record: %+v", meter.results)
	}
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
