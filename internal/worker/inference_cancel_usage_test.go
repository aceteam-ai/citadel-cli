package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
)

// deltaSignalWriter counts forwarded deltas (content and reasoning) and
// signals once it has seen want of them.
type deltaSignalWriter struct {
	NoOpStreamWriter
	mu    sync.Mutex
	seen  int
	want  int
	ready chan struct{}
}

func newDeltaSignalWriter(want int) *deltaSignalWriter {
	return &deltaSignalWriter{want: want, ready: make(chan struct{})}
}

func (w *deltaSignalWriter) note() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen++
	if w.seen == w.want {
		close(w.ready)
	}
}

func (w *deltaSignalWriter) WriteChunk(string, int) error { w.note(); return nil }

func (w *deltaSignalWriter) WriteReasoningChunk(string, int) error { w.note(); return nil }

// stoppingEngine serves frames, flushes, then either holds the response open
// until the request is cancelled (stop "cancel") or breaks the connection off
// mid-stream (stop "engine_error"). It records the request body.
func stoppingEngine(t *testing.T, frames []string, stop string, gotBody *map[string]any, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		_ = json.Unmarshal(raw, gotBody)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		for _, f := range frames {
			_, _ = io.WriteString(w, f)
		}
		w.(http.Flusher).Flush()
		if stop == "engine_error" {
			// Drop the connection without ending the chunked body: the reader
			// sees an unexpected EOF, as when an engine process dies mid-stream.
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		<-r.Context().Done()
	}))
}

// TestStoppedStreamCarriesPartialUsage: a streamed generation stopped before it
// finished (cancelled, or the engine broke off) returns a failure whose usage
// holds the counts known at the stop. The completion count is the deltas seen,
// or the engine's running count when it reported one; the prompt count is
// present only when the engine reported it, never a guessed 0
// (aceteam-ai/aceteam#16052).
func TestStoppedStreamCarriesPartialUsage(t *testing.T) {
	sse := func(frames ...string) []string {
		out := make([]string, len(frames))
		for i, f := range frames {
			out[i] = "data: " + f + "\n\n"
		}
		return out
	}
	ndjson := func(lines ...string) []string {
		out := make([]string, len(lines))
		for i, l := range lines {
			out[i] = l + "\n"
		}
		return out
	}
	messages := []map[string]any{{"role": "user", "content": "hi"}}

	cases := []struct {
		name    string
		backend string
		chat    bool
		frames  []string
		deltas  int // deltas the writer sees before the stop
		want    map[string]any
		// wantRunning: the request must ask vLLM for running usage.
		wantRunning bool
	}{
		{
			name: "vllm chat with running usage", backend: "vllm", chat: true,
			frames: sse(
				`{"choices":[{"delta":{"content":"Hel"}}],"usage":{"prompt_tokens":11,"completion_tokens":1,"total_tokens":12}}`,
				`{"choices":[{"delta":{"content":"lo"}}],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}}`,
				`{"choices":[{"delta":{"reasoning_content":"hm"}}],"usage":{"prompt_tokens":11,"completion_tokens":3,"total_tokens":14,"prompt_tokens_details":{"cached_tokens":8}}}`),
			deltas: 3,
			want: map[string]any{"prompt_tokens": 11, "completion_tokens": 3, "total_tokens": 14,
				"prompt_tokens_details": map[string]any{"cached_tokens": 8}},
			wantRunning: true,
		},
		{
			name: "vllm chat with an engine that ignores running usage", backend: "vllm", chat: true,
			frames: sse(
				`{"choices":[{"delta":{"content":"a"}}]}`,
				`{"choices":[{"delta":{"content":"b"}}]}`),
			deltas: 2, want: map[string]any{"completion_tokens": 2}, wantRunning: true,
		},
		{
			name: "vllm completions", backend: "vllm",
			frames: sse(
				`{"choices":[{"text":"a"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`,
				`{"choices":[{"text":"b"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`),
			deltas: 2, want: map[string]any{"prompt_tokens": 4, "completion_tokens": 2, "total_tokens": 6}, wantRunning: true,
		},
		{
			name: "sglang completions", backend: "sglang",
			frames: sse(`{"choices":[{"text":"a"}]}`, `{"choices":[{"text":"b"}]}`, `{"choices":[{"text":"c"}]}`),
			deltas: 3, want: map[string]any{"completion_tokens": 3},
		},
		{
			name: "llama.cpp chat", backend: "llamacpp", chat: true,
			frames: sse(`{"choices":[{"delta":{"content":"a"}}]}`, `{"choices":[{"delta":{"content":"b"}}]}`),
			deltas: 2, want: map[string]any{"completion_tokens": 2},
		},
		{
			name: "llama.cpp native", backend: "llamacpp",
			frames: sse(`{"content":"a","stop":false}`, `{"content":"b","stop":false}`),
			deltas: 2, want: map[string]any{"completion_tokens": 2},
		},
		{
			name: "ollama chat", backend: "ollama", chat: true,
			frames: ndjson(`{"message":{"content":"a"},"done":false}`, `{"message":{"thinking":"t"},"done":false}`),
			deltas: 2, want: map[string]any{"completion_tokens": 2},
		},
		{
			name: "ollama generate", backend: "ollama",
			frames: ndjson(`{"response":"a","done":false}`, `{"response":"b","done":false}`, `{"response":"c","done":false}`),
			deltas: 3, want: map[string]any{"completion_tokens": 3},
		},
	}

	for _, stop := range []string{"cancel", "engine_error"} {
		for _, tc := range cases {
			t.Run(stop+"/"+tc.name, func(t *testing.T) {
				var mu sync.Mutex
				var gotBody map[string]any
				ts := stoppingEngine(t, tc.frames, stop, &gotBody, &mu)
				defer ts.Close()

				h := NewLLMInferenceHandler()
				h.baseURLs[tc.backend] = ts.URL
				payload := map[string]any{"model": "m", "backend": tc.backend, "stream": true}
				if tc.chat {
					payload["messages"] = messages
				} else {
					payload["prompt"] = "hi"
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				writer := newDeltaSignalWriter(tc.deltas)
				if stop == "cancel" {
					go func() {
						select {
						case <-writer.ready:
							cancel()
						case <-time.After(5 * time.Second):
						}
					}()
				}
				result, err := h.Execute(ctx, &Job{ID: "j", Type: JobTypeLLMInference, Payload: payload}, writer)
				if err != nil {
					t.Fatalf("Execute: %v", err)
				}
				if result == nil || result.Status != JobStatusFailure {
					t.Fatalf("result = %+v, want a failure", result)
				}
				if got := result.Output["usage"]; !reflect.DeepEqual(got, tc.want) {
					t.Errorf("usage = %#v, want %#v", got, tc.want)
				}
				mu.Lock()
				defer mu.Unlock()
				opts, _ := gotBody["stream_options"].(map[string]any)
				if got := opts["continuous_usage_stats"] == true; got != tc.wantRunning {
					t.Errorf("continuous_usage_stats requested = %v, want %v (stream_options %v)", got, tc.wantRunning, gotBody["stream_options"])
				}
			})
		}
	}
}

// A job cancelled before the engine sent anything has no usage at all.
func TestStoppedStreamWithoutFramesHasNoUsage(t *testing.T) {
	var mu sync.Mutex
	var gotBody map[string]any
	ts := stoppingEngine(t, nil, "cancel", &gotBody, &mu)
	defer ts.Close()
	h := NewLLMInferenceHandler()
	h.baseURLs["vllm"] = ts.URL
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	payload := map[string]any{"model": "m", "backend": "vllm", "stream": true, "messages": []map[string]any{{"role": "user", "content": "hi"}}}
	result, err := h.Execute(ctx, &Job{ID: "j", Type: JobTypeLLMInference, Payload: payload}, &NoOpStreamWriter{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result == nil || result.Status == JobStatusSuccess {
		t.Fatalf("result = %+v, want a failure", result)
	}
	if u, present := result.Output["usage"]; present {
		t.Fatalf("a stream that produced nothing must carry no usage, got %v", u)
	}
}

// cancelResultWriter is a MockStreamWriter that also accepts a cancelled
// terminal with a partial result.
type cancelResultWriter struct {
	MockStreamWriter
	resultMu sync.Mutex
	result   map[string]any
}

func (w *cancelResultWriter) WriteCancelledResult(reason string, result map[string]any) error {
	w.resultMu.Lock()
	w.result = result
	w.resultMu.Unlock()
	return w.WriteCancelled(reason)
}

func (w *cancelResultWriter) cancelledResult() map[string]any {
	w.resultMu.Lock()
	defer w.resultMu.Unlock()
	return w.result
}

// partialUsageHandler runs until its context is cancelled, then returns the
// stopped-stream failure the real handler returns, with or without usage.
type partialUsageHandler struct {
	usage   map[string]any
	running chan struct{}
}

func (h *partialUsageHandler) CanHandle(jt string) bool { return jt == JobTypeLLMInference }

func (h *partialUsageHandler) Execute(ctx context.Context, _ *Job, _ StreamWriter) (*JobResult, error) {
	close(h.running)
	<-ctx.Done()
	result := &JobResult{Status: JobStatusFailure, Error: ctx.Err(), Output: map[string]any{"error": ctx.Err().Error()}}
	if h.usage != nil {
		result.Output["usage"] = h.usage
	}
	return result, nil
}

// TestRunnerBatchedCancelPublishesPartialUsage: a batched inference job
// cancelled mid-generation publishes a cancelled terminal (never an end or an
// error) whose result carries the usage counted up to the stop, and is Acked.
// A job stopped before the engine produced anything publishes a plain
// cancelled terminal with no result.
func TestRunnerBatchedCancelPublishesPartialUsage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		usage map[string]any
	}{
		{"with usage", map[string]any{"prompt_tokens": 11, "completion_tokens": 3, "total_tokens": 14}},
		{"completion only", map[string]any{"completion_tokens": 2}},
		{"nothing generated", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &partialUsageHandler{usage: tc.usage, running: make(chan struct{})}
			source := NewMockJobSource("test", []*Job{inferenceJob("j1", "vllm", "m")})
			runner := NewRunner(source, []JobHandler{h}, RunnerConfig{
				WorkerID: "test-worker", NodeID: "42", MaxConcurrency: 1,
				GPUTracker: NewGPUTracker(1), ActivityFn: func(string, string) {},
				InferenceConcurrency: &InferenceConcurrency{Engines: map[string]int{"vllm": 2}},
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
			got := writer.cancelledResult()
			if tc.usage == nil {
				if got != nil {
					t.Fatalf("no usage known, yet the cancelled event carried %v", got)
				}
				return
			}
			if !reflect.DeepEqual(got, map[string]any{"usage": tc.usage}) {
				t.Fatalf("cancelled result = %#v, want usage %#v", got, tc.usage)
			}
		})
	}
}

// The cancelled event puts the partial result under data.result, the key an
// end event uses, and carries no result key when there is none.
func TestCancelledDataShape(t *testing.T) {
	usage := map[string]any{"completion_tokens": 2}
	if got := cancelledData("stop", map[string]any{"usage": usage}); !reflect.DeepEqual(got, map[string]any{"reason": "stop", "result": map[string]any{"usage": usage}}) {
		t.Fatalf("data = %#v", got)
	}
	if got := cancelledData("stop", nil); !reflect.DeepEqual(got, map[string]any{"reason": "stop"}) {
		t.Fatalf("data without a result = %#v", got)
	}
	// The runner's clock wrapper forwards the result to the transport writer.
	inner := &cancelResultWriter{}
	wrapped := observeStream(inner, newDeliveryClock(time.Now, nil))
	if err := writeCancelled(wrapped, "stop", map[string]any{"usage": usage}); err != nil {
		t.Fatal(err)
	}
	if !inner.cancelled || !reflect.DeepEqual(inner.cancelledResult(), map[string]any{"usage": usage}) {
		t.Fatalf("clock wrapper dropped the result: cancelled=%v result=%v", inner.cancelled, inner.cancelledResult())
	}
}

// An llm_inference job's conversation never enters a dead-letter entry or a
// job rendering, and its stream entry is deleted at the terminal ACK, including
// the copy an unserved requeue adds for another node (aceteam-ai/aceteam#16052).
func TestLLMInferenceConversationNotRetained(t *testing.T) {
	const secret = "SYNTHETIC-CONVERSATION-16052"
	payload := map[string]any{
		"model": "m", "backend": "vllm", "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": secret}},
		"prompt":   secret, "tools": []any{map[string]any{"description": secret}},
		"response_format": map[string]any{"schema": secret},
	}
	retained := jobprivacy.Payload(JobTypeLLMInference, payload)
	if strings.Contains(fmt.Sprint(retained), secret) {
		t.Fatalf("retained payload kept the conversation: %v", retained)
	}
	if retained["model"] != "m" || retained["backend"] != "vllm" {
		t.Fatalf("retained payload lost routing fields: %v", retained)
	}
	if _, ok := payload["messages"]; !ok {
		t.Fatal("the in-flight payload must be left intact")
	}
	if _, changed := jobprivacy.Retained(JobTypeLLMInference, map[string]any{"model": "m"}); changed {
		t.Fatal("a payload without content must be unchanged")
	}
	if got, changed := jobprivacy.Retained(JobTypeEmbedding, map[string]any{"messages": "kept"}); changed || got["messages"] != "kept" {
		t.Fatal("another job type lost its fields")
	}

	raw, url := fileFetchDisposableRedis(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const queue = "jobs:v1:inference:privacy"
	mk := func() *RedisSource {
		s := NewRedisSource(RedisSourceConfig{URL: url, QueueName: queue, ConsumerGroup: "workers", BlockMs: 50, LogFn: func(string, string) {}})
		if err := s.Connect(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	source, peer := mk(), mk()
	body, _ := json.Marshal(payload)
	originalID := enqueueTestJob(t, raw, queue, map[string]any{"jobId": "inf-requeue", "type": JobTypeLLMInference, "payload": string(body)})
	job, err := source.Next(ctx)
	if err != nil || job == nil {
		t.Fatalf("first claim: %v", err)
	}
	rendered, _ := json.Marshal(job)
	if strings.Contains(string(rendered), secret) || strings.Contains(fmt.Sprintf("%v", job), secret) {
		t.Fatal("a rendering of the job carries the conversation")
	}
	if err := source.Nack(ctx, job, &InferenceUnservedError{Cause: errors.New("not served here")}); err != nil {
		t.Fatal(err)
	}
	if rows, _ := raw.XRange(ctx, queue, originalID, originalID).Result(); len(rows) != 0 {
		t.Fatal("the requeue left the original entry in the stream")
	}
	claimed, err := peer.Next(ctx)
	if err != nil || claimed == nil || claimed.ID != job.ID {
		t.Fatalf("peer claim = %v, %v", claimed, err)
	}
	if err := peer.Fail(ctx, claimed, errors.New("synthetic failure"), nil); err != nil {
		t.Fatal(err)
	}
	for _, stream := range []string{queue, "dlq:v1:privacy"} {
		rows, err := raw.XRange(ctx, stream, "-", "+").Result()
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if strings.Contains(fmt.Sprint(r.Values), secret) {
				t.Fatalf("%s still holds the conversation after the terminal outcome: %v", stream, r.ID)
			}
		}
	}

}
