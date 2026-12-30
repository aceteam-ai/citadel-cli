package worker

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// livenessRecorder records progress events and chunks in order.
type livenessRecorder struct {
	NoOpStreamWriter
	mu       sync.Mutex
	progress []map[string]any
	chunks   int
	// phaseAtChunk is how many progress events preceded the first chunk.
	progressBeforeChunk int
}

func (w *livenessRecorder) WriteChunk(string, int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.chunks == 0 {
		w.progressBeforeChunk = len(w.progress)
	}
	w.chunks++
	return nil
}

func (w *livenessRecorder) WriteProgress(event map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	copied := make(map[string]any, len(event))
	for k, v := range event {
		copied[k] = v
	}
	w.progress = append(w.progress, copied)
	return nil
}

func (w *livenessRecorder) snapshot() ([]map[string]any, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]map[string]any(nil), w.progress...), w.progressBeforeChunk
}

// slowEngine answers the readiness probe, then holds each request for
// prefill before streaming one token, holding again for decode, then ending.
// With hold set it instead waits for the request to be cancelled.
func slowEngine(t *testing.T, prefill, decode time.Duration, hold bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = io.ReadAll(r.Body)
		if hold {
			<-r.Context().Done()
			return
		}
		select {
		case <-time.After(prefill):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"hi"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-time.After(decode):
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
}

const livenessSecret = "SYNTHETIC-PROMPT-1571"

func livenessPayload(stream bool) map[string]any {
	return map[string]any{
		"model": "m", "backend": "vllm", "stream": stream,
		"messages": []any{map[string]any{"role": "user", "content": livenessSecret}},
	}
}

// assertLivenessShape: a liveness event carries only elapsed seconds and the
// phase, never payload content.
func assertLivenessShape(t *testing.T, event map[string]any) {
	t.Helper()
	for k, v := range event {
		switch k {
		case "elapsed_seconds":
			if _, ok := v.(int); !ok {
				t.Errorf("elapsed_seconds = %#v, want an int", v)
			}
		case "phase":
		default:
			t.Errorf("liveness event carries unexpected key %q (%v)", k, v)
		}
		if s, ok := v.(string); ok && s == livenessSecret {
			t.Errorf("liveness event leaked payload content in %q", k)
		}
	}
}

// TestInferenceLivenessTicksDuringSlowPrefill: while a streaming engine request
// is in prefill the handler publishes progress with phase prefill, switches to
// generating after the first token, and publishes nothing once Execute has
// returned.
func TestInferenceLivenessTicksDuringSlowPrefill(t *testing.T) {
	ts := slowEngine(t, 300*time.Millisecond, 200*time.Millisecond, false)
	defer ts.Close()
	h := NewLLMInferenceHandler()
	h.baseURLs["vllm"] = ts.URL
	h.livenessEvery = 40 * time.Millisecond
	w := &livenessRecorder{}

	result, err := h.Execute(context.Background(), &Job{ID: "j", Type: JobTypeLLMInference, Payload: livenessPayload(true)}, w)
	if err != nil || result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("Execute = %+v, %v; want success", result, err)
	}
	progress, before := w.snapshot()
	if before < 2 {
		t.Fatalf("want at least 2 liveness ticks during prefill, got %d (%v)", before, progress)
	}
	for _, e := range progress[:before] {
		assertLivenessShape(t, e)
		if e["phase"] != livenessPhasePrefill {
			t.Errorf("tick before the first token has phase %v, want prefill", e["phase"])
		}
	}
	after := progress[before:]
	if len(after) == 0 {
		t.Fatalf("want a liveness tick while generating, got none")
	}
	for _, e := range after {
		assertLivenessShape(t, e)
		if e["phase"] != livenessPhaseGenerating {
			t.Errorf("tick after the first token has phase %v, want generating", e["phase"])
		}
	}

	time.Sleep(150 * time.Millisecond)
	if again, _ := w.snapshot(); len(again) != len(progress) {
		t.Fatalf("liveness ticked after Execute returned: %d then %d", len(progress), len(again))
	}
}

// TestInferenceLivenessBufferedHasNoPhase: a buffered request still gets
// liveness ticks, but without a phase the node cannot observe.
func TestInferenceLivenessBufferedHasNoPhase(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = io.ReadAll(r.Body)
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer ts.Close()
	h := NewLLMInferenceHandler()
	h.baseURLs["vllm"] = ts.URL
	h.livenessEvery = 40 * time.Millisecond
	w := &livenessRecorder{}

	result, err := h.Execute(context.Background(), &Job{ID: "j", Type: JobTypeLLMInference, Payload: livenessPayload(false)}, w)
	if err != nil || result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("Execute = %+v, %v; want success", result, err)
	}
	progress, _ := w.snapshot()
	if len(progress) < 2 {
		t.Fatalf("want liveness ticks on a buffered request, got %v", progress)
	}
	for _, e := range progress {
		assertLivenessShape(t, e)
		if _, ok := e["phase"]; ok {
			t.Errorf("buffered tick claims a phase: %v", e)
		}
	}
}

// TestInferenceLivenessStopsOnCancel: cancelling the job context ends the
// engine request and the ticker; nothing is published afterwards.
func TestInferenceLivenessStopsOnCancel(t *testing.T) {
	ts := slowEngine(t, 0, 0, true)
	defer ts.Close()
	h := NewLLMInferenceHandler()
	h.baseURLs["vllm"] = ts.URL
	h.livenessEvery = 30 * time.Millisecond
	w := &livenessRecorder{}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if p, _ := w.snapshot(); len(p) >= 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	done := make(chan struct{})
	go func() {
		_, _ = h.Execute(ctx, &Job{ID: "j", Type: JobTypeLLMInference, Payload: livenessPayload(true)}, w)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return after cancel")
	}
	progress, _ := w.snapshot()
	if len(progress) < 2 {
		t.Fatalf("want ticks before the cancel, got %v", progress)
	}
	time.Sleep(120 * time.Millisecond)
	if again, _ := w.snapshot(); len(again) != len(progress) {
		t.Fatalf("liveness ticked after cancel: %d then %d", len(progress), len(again))
	}
}

// TestInferenceLivenessLoadingModelPhase: the Ollama cold-load `loading`
// progress the engine path writes sets the loading_model phase until a token.
func TestInferenceLivenessLoadingModelPhase(t *testing.T) {
	h := NewLLMInferenceHandler()
	h.livenessEvery = time.Hour
	w := &livenessRecorder{}
	live, stop := h.startInferenceLiveness(context.Background(), w, true)
	defer stop()
	ls := live.(*livenessStream)
	ls.tick(0)
	_ = live.WriteProgress(map[string]any{"stage": "loading", "backend": "ollama", "model": "m", "eta_seconds": 9})
	ls.tick(15 * time.Second)
	_ = live.WriteChunk("x", 0)
	_ = live.WriteProgress(map[string]any{"stage": "loading"})
	ls.tick(30 * time.Second)
	progress, _ := w.snapshot()
	want := []string{livenessPhasePrefill, "", livenessPhaseLoadingModel, "", livenessPhaseGenerating}
	if len(progress) != len(want) {
		t.Fatalf("progress = %v", progress)
	}
	for i, phase := range want {
		if phase == "" {
			continue // the forwarded cold-load event itself
		}
		if progress[i]["phase"] != phase {
			t.Errorf("event %d phase = %v, want %s", i, progress[i]["phase"], phase)
		}
	}
	if progress[4]["elapsed_seconds"] != 30 {
		t.Errorf("elapsed_seconds = %v, want 30", progress[4]["elapsed_seconds"])
	}
}

// TestRunnerUnbatchedInferenceCancelMidGeneration: an llm_inference job on the
// ordinary path (no GPU tracker, no batched lane) stops when the platform sets
// its cancel flag mid-run: the handler context ends, one cancelled terminal is
// published, and the job is Acked.
func TestRunnerUnbatchedInferenceCancelMidGeneration(t *testing.T) {
	h := &partialUsageHandler{usage: map[string]any{"completion_tokens": 2}, running: make(chan struct{})}
	source := NewMockJobSource("test", []*Job{inferenceJob("j1", "ollama", "m")})
	runner := NewRunner(source, []JobHandler{h}, RunnerConfig{
		WorkerID: "test-worker", NodeID: "42", MaxConcurrency: 1,
		ActivityFn: func(string, string) {},
	})
	runner.batchedCancelPoll = 10 * time.Millisecond
	writer := &cancelResultWriter{}
	runner.WithStreamWriterFactory(func(*Job) StreamWriter { return writer })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	done := make(chan struct{})
	go func() { runner.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	select {
	case <-h.running:
	case <-time.After(5 * time.Second):
		t.Fatal("job did not start")
	}
	source.SetCancelled("j1")
	if !laneWaitFor(5*time.Second, func() bool { return ackedIDs(source)["j1"] }) {
		t.Fatal("cancelled job was not Acked")
	}
	if !writer.cancelled || writer.ended || writer.errored {
		t.Fatalf("want only a cancelled terminal: cancelled=%v ended=%v errored=%v", writer.cancelled, writer.ended, writer.errored)
	}
	if got := writer.cancelledResult(); got == nil || got["usage"] == nil {
		t.Fatalf("cancelled event must carry the partial usage, got %v", got)
	}
}
