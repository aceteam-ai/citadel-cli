package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// coldLoadTestClock is a fake clock for the ollama cold-load loop. Its wait
// advances time immediately instead of sleeping, so a test can assert the
// 10s progress cadence without spending 10s.
type coldLoadTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newColdLoadTestClock() *coldLoadTestClock {
	return &coldLoadTestClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *coldLoadTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *coldLoadTestClock) wait(ctx context.Context, d time.Duration) bool {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return ctx.Err() == nil
}

// coldLoadRecordingStream records the fake-clock instant of every progress
// event alongside the standard mock capture.
type coldLoadRecordingStream struct {
	MockStreamWriter
	clock      *coldLoadTestClock
	progressAt []time.Time
}

func (w *coldLoadRecordingStream) WriteProgress(event map[string]any) error {
	w.progressAt = append(w.progressAt, w.clock.Now())
	return w.MockStreamWriter.WriteProgress(event)
}

// coldLoadOllamaServer is a fake ollama whose /api/ps reports an empty resident
// set for the first notResidentPolls calls, then reports model resident. The
// chat endpoint blocks until residency is observed, which is exactly the
// cold-load shape: the request is what triggers the load.
type coldLoadOllamaServer struct {
	server          *httptest.Server
	model           string
	notResidentPoll int
	reply           string

	mu         sync.Mutex
	psCalls    int
	chatCalls  int
	loaded     chan struct{}
	loadedOnce sync.Once
}

func newColdLoadOllamaServer(t *testing.T, model, reply string, notResidentPolls int) *coldLoadOllamaServer {
	t.Helper()
	s := &coldLoadOllamaServer{
		model:           model,
		notResidentPoll: notResidentPolls,
		reply:           reply,
		loaded:          make(chan struct{}),
	}
	s.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"` + model + `"}]}`))
		case "/api/ps":
			s.mu.Lock()
			s.psCalls++
			n := s.psCalls
			s.mu.Unlock()
			if n <= s.notResidentPoll {
				_, _ = w.Write([]byte(`{"models":[]}`))
				return
			}
			s.loadedOnce.Do(func() { close(s.loaded) })
			_, _ = w.Write([]byte(`{"models":[{"name":"` + model + `","model":"` + model + `"}]}`))
		case "/api/chat":
			s.mu.Lock()
			s.chatCalls++
			s.mu.Unlock()
			<-s.loaded
			_, _ = w.Write([]byte(reply))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.server.Close)
	return s
}

func (s *coldLoadOllamaServer) calls() (ps, chat int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.psCalls, s.chatCalls
}

func coldLoadJob(model string, stream bool) *Job {
	return &Job{
		ID:   "job-cold-load",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    model,
			"backend":  "ollama",
			"stream":   stream,
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		},
	}
}

// TestOllamaColdLoad_NotResidentPublishesLoadingProgress pins the core signal:
// a model absent from /api/ps publishes `loading` with the model and ETA before
// the engine request returns and repeats it every 10s while the load runs.
func TestOllamaColdLoad_NotResidentPublishesLoadingProgress(t *testing.T) {
	const model = "gemma3:4b"
	// One progress event at t=0 and again at t=10/20/30, then residency at
	// t=32 (the poll after the third repeat).
	srv := newColdLoadOllamaServer(t, model, `{"message":{"content":"ready"},"done":true}`, 31)

	clock := newColdLoadTestClock()
	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = srv.server.URL
	h.now = clock.Now
	h.loadWait = clock.wait

	stream := &coldLoadRecordingStream{clock: clock}
	result, err := h.Execute(context.Background(), coldLoadJob(model, true), stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := result.Output["content"].(string); got != "ready" {
		t.Fatalf("content = %q, want ready", got)
	}

	if ps, chat := srv.calls(); ps == 0 || chat != 1 {
		t.Fatalf("/api/ps=/api/chat calls = %d/%d, want at least one ps check and exactly one chat", ps, chat)
	}

	if len(stream.progress) != 4 {
		t.Fatalf("progress events = %d (%v), want 4", len(stream.progress), stream.progress)
	}
	wantETAs := []int{60, 50, 40, 30}
	for i, event := range stream.progress {
		if got, _ := event["stage"].(string); got != "loading" {
			t.Errorf("event %d stage = %q, want loading", i, got)
		}
		if got, _ := event["backend"].(string); got != "ollama" {
			t.Errorf("event %d backend = %q, want ollama", i, got)
		}
		if got, _ := event["model"].(string); got != model {
			t.Errorf("event %d model = %q, want %s", i, got, model)
		}
		if got, _ := event["eta_seconds"].(int); got != wantETAs[i] {
			t.Errorf("event %d eta_seconds = %d, want %d", i, got, wantETAs[i])
		}
	}
	for i := 1; i < len(stream.progressAt); i++ {
		if gap := stream.progressAt[i].Sub(stream.progressAt[i-1]); gap != 10*time.Second {
			t.Errorf("progress gap %d = %s, want 10s", i, gap)
		}
	}
}

// TestOllamaColdLoad_ResidentAddsNoProgress asserts a resident model takes the
// normal fast path: exactly one /api/ps check, no progress events, and no
// cold-load wait.
func TestOllamaColdLoad_ResidentAddsNoProgress(t *testing.T) {
	const model = "gemma3:4b"
	srv := newColdLoadOllamaServer(t, model, `{"message":{"content":"served"},"done":true}`, 0)

	clock := newColdLoadTestClock()
	waited := false
	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = srv.server.URL
	h.now = clock.Now
	h.loadWait = func(context.Context, time.Duration) bool {
		waited = true
		return true
	}

	stream := &coldLoadRecordingStream{clock: clock}
	result, err := h.Execute(context.Background(), coldLoadJob(model, false), stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if len(stream.progress) != 0 {
		t.Fatalf("progress events = %v, want none for a resident model", stream.progress)
	}
	if waited {
		t.Fatalf("cold-load wait ran for a resident model")
	}
	if ps, chat := srv.calls(); ps != 1 || chat != 1 {
		t.Fatalf("/api/ps=/api/chat calls = %d/%d, want 1/1", ps, chat)
	}
}

// TestOllamaColdLoad_BufferedOverBudgetReturnsWarming asserts a buffered job
// projected past the 120s platform budget keeps the model_warming contract
// instead of blocking the dispatch into a timeout.
func TestOllamaColdLoad_BufferedOverBudgetReturnsWarming(t *testing.T) {
	const model = "gemma3:4b"
	srv := newColdLoadOllamaServer(t, model, `{"message":{"content":"should-not-run"},"done":true}`, 1<<30)

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = srv.server.URL
	h.recordOllamaLoad(model, 180*time.Second)

	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), coldLoadJob(model, false), stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("warming must be a SUCCESS result, got %+v", result)
	}
	if got, _ := result.Output["status"].(string); got != "model_warming" {
		t.Fatalf("status = %q, want model_warming", got)
	}
	if got, _ := result.Output["eta_seconds"].(int); got != 180 {
		t.Fatalf("eta_seconds = %v, want the measured 180s", result.Output["eta_seconds"])
	}
	if len(stream.progress) != 0 {
		t.Fatalf("buffered warming must not publish loading progress, got %v", stream.progress)
	}
	if _, chat := srv.calls(); chat != 0 {
		t.Fatalf("/api/chat calls = %d, want 0 (buffered job must not block on the load)", chat)
	}
}

// TestOllamaColdLoad_PSFailureFallsThrough asserts an unreadable /api/ps never
// fails or delays the job: it proxies as before.
func TestOllamaColdLoad_PSFailureFallsThrough(t *testing.T) {
	const model = "gemma3:4b"
	var chatCalls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"` + model + `"}]}`))
		case "/api/ps":
			http.Error(w, "unavailable", http.StatusInternalServerError)
		case "/api/chat":
			chatCalls++
			_, _ = w.Write([]byte(`{"message":{"content":"served-anyway"},"done":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL
	h.loadWait = func(context.Context, time.Duration) bool {
		t.Fatalf("/api/ps failure must not enter the cold-load loop")
		return false
	}

	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), coldLoadJob(model, true), stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success on /api/ps failure", result)
	}
	if got, _ := result.Output["content"].(string); got != "served-anyway" {
		t.Fatalf("content = %q, want served-anyway", got)
	}
	if len(stream.progress) != 0 {
		t.Fatalf("progress events = %v, want none without a residency answer", stream.progress)
	}
	if chatCalls != 1 {
		t.Fatalf("/api/chat calls = %d, want 1", chatCalls)
	}
}

// TestOllamaColdLoad_MeasuredLoadDrivesETA asserts the first progress event
// quotes the last measured load for the model rather than the default.
func TestOllamaColdLoad_MeasuredLoadDrivesETA(t *testing.T) {
	const model = "gemma3:4b"
	// Residency on the second /api/ps call keeps the test short; the first
	// progress event is already published at t=0.
	srv := newColdLoadOllamaServer(t, model, `{"message":{"content":"ready"},"done":true}`, 1)

	clock := newColdLoadTestClock()
	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = srv.server.URL
	h.now = clock.Now
	h.loadWait = clock.wait
	h.recordOllamaLoad(model, 45*time.Second)

	stream := &coldLoadRecordingStream{clock: clock}
	result, err := h.Execute(context.Background(), coldLoadJob(model, true), stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if len(stream.progress) == 0 {
		t.Fatal("no loading progress published")
	}
	if got, _ := stream.progress[0]["eta_seconds"].(int); got != 45 {
		t.Fatalf("first eta_seconds = %d, want measured 45", got)
	}
}
