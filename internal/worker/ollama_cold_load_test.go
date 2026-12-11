package worker

import (
	"context"
	"fmt"
	"math"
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
// cold-load shape: the request is what triggers the load. The generate endpoint
// models the detached load a buffered warming answer starts; a test can hold it
// open to prove the background load is single-flight.
type coldLoadOllamaServer struct {
	server          *httptest.Server
	model           string
	notResidentPoll int
	reply           string

	mu                  sync.Mutex
	psCalls             int
	chatCalls           int
	generateCalls       int
	generateRelease     chan struct{}
	loaded              chan struct{}
	loadedOnce          sync.Once
	generateStarted     chan struct{}
	generateStartedOnce sync.Once
	generateExtra       chan struct{}
	generateExtraOnce   sync.Once
}

func newColdLoadOllamaServer(t *testing.T, model, reply string, notResidentPolls int) *coldLoadOllamaServer {
	t.Helper()
	s := &coldLoadOllamaServer{
		model:           model,
		notResidentPoll: notResidentPolls,
		reply:           reply,
		loaded:          make(chan struct{}),
		generateStarted: make(chan struct{}),
		generateExtra:   make(chan struct{}),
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
		case "/api/generate":
			s.mu.Lock()
			s.generateCalls++
			n := s.generateCalls
			release := s.generateRelease
			s.mu.Unlock()
			s.generateStartedOnce.Do(func() { close(s.generateStarted) })
			if n > 1 {
				s.generateExtraOnce.Do(func() { close(s.generateExtra) })
			}
			if release != nil {
				<-release
			}
			_, _ = w.Write([]byte(`{"model":"` + model + `","done":true,"done_reason":"load"}`))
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

func (s *coldLoadOllamaServer) generateCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generateCalls
}

// holdGenerate makes /api/generate block until the returned release func runs,
// so a test can issue a second job while the first load is still in flight.
func (s *coldLoadOllamaServer) holdGenerate() (release func()) {
	ch := make(chan struct{})
	s.mu.Lock()
	s.generateRelease = ch
	s.mu.Unlock()

	var once sync.Once
	return func() { once.Do(func() { close(ch) }) }
}

func (s *coldLoadOllamaServer) waitGenerateStarted(t *testing.T) {
	t.Helper()
	select {
	case <-s.generateStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("background load did not reach /api/generate")
	}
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
// instead of blocking the dispatch into a timeout, and that it starts exactly
// one detached load before returning so retries have something to attach to.
func TestOllamaColdLoad_BufferedOverBudgetReturnsWarming(t *testing.T) {
	const model = "gemma3:4b"
	srv := newColdLoadOllamaServer(t, model, `{"message":{"content":"should-not-run"},"done":true}`, 1<<30)
	release := srv.holdGenerate()
	t.Cleanup(release)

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

	srv.waitGenerateStarted(t)
	if got := srv.generateCount(); got != 1 {
		t.Fatalf("generate calls = %d, want exactly one detached load", got)
	}

	// A second retry while the first load is still in flight must not start a
	// duplicate load.
	result, err = h.Execute(context.Background(), coldLoadJob(model, false), stream)
	if err != nil {
		t.Fatalf("second Execute error: %v", err)
	}
	if got, _ := result.Output["status"].(string); got != "model_warming" {
		t.Fatalf("second status = %q, want model_warming", got)
	}
	if got, _ := result.Output["eta_seconds"].(int); got != 180 {
		t.Fatalf("second eta_seconds = %v, want the measured 180s", result.Output["eta_seconds"])
	}
	select {
	case <-srv.generateExtra:
		t.Fatal("second retry started a duplicate background load")
	case <-time.After(50 * time.Millisecond):
	}
	if got := srv.generateCount(); got != 1 {
		t.Fatalf("generate calls = %d, want exactly one detached load", got)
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

// TestOllamaColdLoad_FailedRequestLeavesDefaultETA asserts a cold-load request
// that fails immediately cannot poison the measured-load table: only a resident
// model or a successful result is evidence the load actually completed.
func TestOllamaColdLoad_FailedRequestLeavesDefaultETA(t *testing.T) {
	const model = "gemma3:4b"
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/tags":
					_, _ = w.Write([]byte(`{"models":[{"name":"` + model + `"}]}`))
				case "/api/ps":
					_, _ = w.Write([]byte(`{"models":[]}`))
				case "/api/chat":
					http.Error(w, "load failed", status)
				default:
					http.NotFound(w, r)
				}
			}))
			defer ts.Close()

			clock := newColdLoadTestClock()
			h := NewLLMInferenceHandler()
			h.baseURLs["ollama"] = ts.URL
			h.now = clock.Now
			h.loadWait = clock.wait

			result, err := h.Execute(context.Background(), coldLoadJob(model, true), &MockStreamWriter{})
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if result == nil || result.Status != JobStatusFailure {
				t.Fatalf("result = %+v, want a failure result from the fake engine", result)
			}
			if got := h.ollamaLoadEstimate(model); got != defaultLoadEstimate("ollama") {
				t.Fatalf("ollamaLoadEstimate = %s, want default %s after a failed load", got, defaultLoadEstimate("ollama"))
			}
		})
	}
}

// TestOllamaColdLoad_CancelledContextRecordsNothing asserts a cancelled job
// does not record a bogus load duration for future ETAs.
func TestOllamaColdLoad_CancelledContextRecordsNothing(t *testing.T) {
	const model = "gemma3:4b"
	// The fake engine holds the cold-load request open, like a real load. It also
	// unblocks on release at cleanup, so a client-side cancellation the server
	// never observes cannot leave an active connection hanging ts.Close.
	started := make(chan struct{})
	release := make(chan struct{})
	var startedOnce sync.Once
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"` + model + `"}]}`))
		case "/api/ps":
			_, _ = w.Write([]byte(`{"models":[]}`))
		case "/api/chat":
			startedOnce.Do(func() { close(started) })
			select {
			case <-r.Context().Done():
			case <-release:
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	defer close(release)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL
	h.loadWait = func(context.Context, time.Duration) bool {
		// Cancel only once the engine request is actually in flight, so this test
		// always exercises a cancellation mid-load instead of the request being
		// rejected before it is sent.
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Error("cold-load request never reached the engine")
		}
		cancel()
		return false
	}

	_, _ = h.Execute(ctx, coldLoadJob(model, true), &MockStreamWriter{})
	if got := h.ollamaLoadEstimate(model); got != defaultLoadEstimate("ollama") {
		t.Fatalf("ollamaLoadEstimate = %s, want default %s after a cancelled job", got, defaultLoadEstimate("ollama"))
	}
}

// TestOllamaColdLoad_SuccessfulLoadRecordedAndReused asserts a cold load timed
// on the fake clock becomes the measured ETA, and the next cold start quotes it
// in its first loading event.
func TestOllamaColdLoad_SuccessfulLoadRecordedAndReused(t *testing.T) {
	const model = "gemma3:4b"
	first := newColdLoadOllamaServer(t, model, `{"message":{"content":"ready"},"done":true}`, 3)

	clock := newColdLoadTestClock()
	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = first.server.URL
	h.now = clock.Now
	h.loadWait = clock.wait

	result, err := h.Execute(context.Background(), coldLoadJob(model, true), &MockStreamWriter{})
	if err != nil {
		t.Fatalf("first Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("first result = %+v, want success", result)
	}

	measured := h.ollamaLoadEstimate(model)
	if measured == defaultLoadEstimate("ollama") {
		t.Fatalf("ollamaLoadEstimate = %s, want a measured value", measured)
	}
	if measured != 3*time.Second {
		t.Fatalf("ollamaLoadEstimate = %s, want the fake-clock measured 3s", measured)
	}

	second := newColdLoadOllamaServer(t, model, `{"message":{"content":"ready"},"done":true}`, 1)
	h.baseURLs["ollama"] = second.server.URL

	stream := &coldLoadRecordingStream{clock: clock}
	result, err = h.Execute(context.Background(), coldLoadJob(model, true), stream)
	if err != nil {
		t.Fatalf("second Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("second result = %+v, want success", result)
	}
	if len(stream.progress) == 0 {
		t.Fatal("second cold start published no loading progress")
	}
	wantETA := int(math.Ceil(measured.Seconds()))
	if got, _ := stream.progress[0]["eta_seconds"].(int); got != wantETA {
		t.Fatalf("second cold start first eta_seconds = %d, want measured %d", got, wantETA)
	}
}
