package worker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// TestLLMInferenceUsageEveryPath drives every engine path, streaming and
// buffered, through Execute against a fake engine and checks the job result
// carries the engine's token counts in the OpenAI usage shape, with cached
// prompt tokens only when the engine reported them (aceteam-ai/aceteam#16052 C2).
func TestLLMInferenceUsageEveryPath(t *testing.T) {
	sse := func(frames ...string) string {
		var b strings.Builder
		for _, f := range frames {
			b.WriteString("data: " + f + "\n\n")
		}
		return b.String()
	}
	ndjson := func(lines ...string) string { return strings.Join(lines, "\n") + "\n" }
	usage := func(p, c, total int, cached ...int) map[string]any {
		out := map[string]any{"prompt_tokens": p, "completion_tokens": c, "total_tokens": total}
		if len(cached) > 0 {
			out["prompt_tokens_details"] = map[string]any{"cached_tokens": cached[0]}
		}
		return out
	}
	messages := []map[string]any{{"role": "user", "content": "hi"}}

	cases := []struct {
		name        string
		backend     string
		chat        bool // messages (chat path) vs prompt
		stream      bool
		path        string
		body        string
		wantContent string
		wantUsage   map[string]any
		// wantIncludeUsage: the request must ask for a usage chunk.
		wantIncludeUsage bool
	}{
		{
			name: "vllm chat stream", backend: "vllm", chat: true, stream: true,
			path: "/v1/chat/completions",
			body: sse(
				`{"choices":[{"delta":{"content":"Hel"}}]}`,
				`{"choices":[{"delta":{"content":"lo"}}]}`,
				`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13,"prompt_tokens_details":{"cached_tokens":8}}}`,
				`[DONE]`),
			wantContent: "Hello", wantUsage: usage(11, 2, 13, 8), wantIncludeUsage: true,
		},
		{
			name: "vllm chat buffered", backend: "vllm", chat: true,
			path:        "/v1/chat/completions",
			body:        `{"choices":[{"message":{"content":"Hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13,"prompt_tokens_details":{"cached_tokens":8}}}`,
			wantContent: "Hello", wantUsage: usage(11, 2, 13, 8),
		},
		{
			name: "vllm chat stream without cached details", backend: "vllm", chat: true, stream: true,
			path: "/v1/chat/completions",
			body: sse(
				`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`,
				`[DONE]`),
			wantContent: "ok", wantUsage: usage(5, 1, 6), wantIncludeUsage: true,
		},
		{
			name: "vllm completions stream", backend: "vllm", stream: true,
			path: "/v1/completions",
			body: sse(
				`{"choices":[{"text":"Hel"}]}`,
				`{"choices":[{"text":"lo","finish_reason":"length"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`,
				`[DONE]`),
			wantContent: "Hello", wantUsage: usage(7, 2, 9), wantIncludeUsage: true,
		},
		{
			name: "vllm completions buffered", backend: "vllm",
			path:        "/v1/completions",
			body:        `{"choices":[{"text":"Hello","finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9,"prompt_tokens_details":{"cached_tokens":0}}}`,
			wantContent: "Hello", wantUsage: usage(7, 2, 9, 0),
		},
		{
			name: "sglang completions stream", backend: "sglang", stream: true,
			path: "/v1/completions",
			body: sse(
				`{"choices":[{"text":"Hi","finish_reason":"stop"}]}`,
				`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`,
				`[DONE]`),
			wantContent: "Hi", wantUsage: usage(3, 1, 4), wantIncludeUsage: true,
		},
		{
			name: "llamacpp chat stream with timings", backend: "llamacpp", chat: true, stream: true,
			path: "/v1/chat/completions",
			body: sse(
				`{"choices":[{"delta":{"content":"Hello"}}]}`,
				`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":4,"total_tokens":24},"timings":{"cache_n":16,"prompt_n":4}}`,
				`[DONE]`),
			wantContent: "Hello", wantUsage: usage(20, 4, 24, 16), wantIncludeUsage: true,
		},
		{
			name: "llamacpp chat buffered with timings", backend: "llamacpp", chat: true,
			path:        "/v1/chat/completions",
			body:        `{"choices":[{"message":{"content":"Hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":4,"total_tokens":24},"timings":{"cache_n":16}}`,
			wantContent: "Hello", wantUsage: usage(20, 4, 24, 16),
		},
		{
			name: "llamacpp native stream", backend: "llamacpp", stream: true,
			path: "/completion",
			body: sse(
				`{"content":"Hel","stop":false}`,
				`{"content":"lo","stop":false}`,
				`{"content":"","stop":true,"tokens_evaluated":9,"tokens_predicted":3,"timings":{"cache_n":4}}`),
			wantContent: "Hello", wantUsage: usage(9, 3, 12, 4),
		},
		{
			name: "llamacpp native buffered", backend: "llamacpp",
			path:        "/completion",
			body:        `{"content":"Hello","tokens_evaluated":9,"tokens_predicted":3,"timings":{"cache_n":4}}`,
			wantContent: "Hello", wantUsage: usage(9, 3, 12, 4),
		},
		{
			name: "llamacpp native stream with top-level cached tokens", backend: "llamacpp", stream: true,
			path: "/completion",
			body: sse(
				`{"content":"Hello","stop":false}`,
				`{"content":"","stop":true,"tokens_evaluated":9,"tokens_predicted":3,"tokens_cached":5,"timings":{"prompt_n":4}}`),
			wantContent: "Hello", wantUsage: usage(9, 3, 12, 5),
		},
		{
			name: "llamacpp native buffered with top-level cached tokens", backend: "llamacpp",
			path:        "/completion",
			body:        `{"content":"Hello","tokens_evaluated":9,"tokens_predicted":3,"tokens_cached":5}`,
			wantContent: "Hello", wantUsage: usage(9, 3, 12, 5),
		},
		{
			name: "llamacpp native top-level cached tokens take precedence", backend: "llamacpp",
			path:        "/completion",
			body:        `{"content":"Hello","tokens_evaluated":9,"tokens_predicted":3,"tokens_cached":0,"timings":{"cache_n":4}}`,
			wantContent: "Hello", wantUsage: usage(9, 3, 12, 0),
		},
		{
			name: "bonsai chat stream", backend: "bonsai", chat: true, stream: true,
			path: "/v1/chat/completions",
			body: sse(
				`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`,
				`[DONE]`),
			wantContent: "ok", wantUsage: usage(2, 1, 3), wantIncludeUsage: true,
		},
		{
			name: "ollama generate stream", backend: "ollama", stream: true,
			path: "/api/generate",
			body: ndjson(
				`{"response":"Hel","done":false}`,
				`{"response":"lo","done":true,"prompt_eval_count":6,"eval_count":2}`),
			wantContent: "Hello", wantUsage: usage(6, 2, 8),
		},
		{
			name: "ollama generate buffered", backend: "ollama",
			path:        "/api/generate",
			body:        `{"response":"Hello","done":true,"prompt_eval_count":6,"eval_count":2}`,
			wantContent: "Hello", wantUsage: usage(6, 2, 8),
		},
		{
			name: "ollama chat stream", backend: "ollama", chat: true, stream: true,
			path: "/api/chat",
			body: ndjson(
				`{"message":{"content":"Hello"},"done":false}`,
				`{"message":{"content":""},"done":true,"prompt_eval_count":6,"eval_count":2}`),
			wantContent: "Hello", wantUsage: usage(6, 2, 8),
		},
		{
			name: "ollama chat buffered", backend: "ollama", chat: true,
			path:        "/api/chat",
			body:        `{"message":{"content":"Hello"},"done":true,"prompt_eval_count":6,"eval_count":2}`,
			wantContent: "Hello", wantUsage: usage(6, 2, 8),
		},
		{
			name: "engine sends no usage", backend: "vllm", chat: true, stream: true,
			path: "/v1/chat/completions",
			body: sse(
				`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
				`[DONE]`),
			wantContent: "ok", wantUsage: usage(0, 0, 0), wantIncludeUsage: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var gotPath string
			var gotBody map[string]any
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				if r.Method != http.MethodPost {
					http.Error(w, "not found", http.StatusNotFound)
					return
				}
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				gotPath = r.URL.Path
				_ = json.Unmarshal(raw, &gotBody)
				mu.Unlock()
				_, _ = w.Write([]byte(tc.body))
			}))
			defer ts.Close()

			h := NewLLMInferenceHandler()
			h.baseURLs[tc.backend] = ts.URL
			payload := map[string]any{"model": "m", "backend": tc.backend, "stream": tc.stream}
			if tc.chat {
				payload["messages"] = messages
			} else {
				payload["prompt"] = "hi"
			}
			result, err := h.Execute(context.Background(), &Job{ID: "j", Type: JobTypeLLMInference, Payload: payload}, &MockStreamWriter{})
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, want success", result)
			}
			mu.Lock()
			defer mu.Unlock()
			if gotPath != tc.path {
				t.Fatalf("engine path = %q, want %q", gotPath, tc.path)
			}
			if got, _ := result.Output["content"].(string); got != tc.wantContent {
				t.Errorf("content = %q, want %q", got, tc.wantContent)
			}
			if got := result.Output["usage"]; !reflect.DeepEqual(got, tc.wantUsage) {
				t.Errorf("usage = %#v, want %#v", got, tc.wantUsage)
			}
			opts, hasOpts := gotBody["stream_options"].(map[string]any)
			if tc.wantIncludeUsage {
				if !hasOpts || opts["include_usage"] != true {
					t.Errorf("streamed request must ask for usage, stream_options = %v", gotBody["stream_options"])
				}
			} else if _, present := gotBody["stream_options"]; present {
				t.Errorf("stream_options must not be sent here, got %v", gotBody["stream_options"])
			}
		})
	}
}

func TestEnsureUsage(t *testing.T) {
	ok := &JobResult{Status: JobStatusSuccess, Output: map[string]any{"content": "x"}}
	ensureUsage(ok)
	if !reflect.DeepEqual(ok.Output["usage"], usageOutput(0, 0, 0, nil)) {
		t.Errorf("a success without usage must get an explicit zero usage, got %v", ok.Output["usage"])
	}
	kept := map[string]any{"prompt_tokens": 1}
	withUsage := &JobResult{Status: JobStatusSuccess, Output: map[string]any{"usage": kept}}
	ensureUsage(withUsage)
	if !reflect.DeepEqual(withUsage.Output["usage"], kept) {
		t.Error("an engine-reported usage must not be replaced")
	}
	warming := modelWarmingResult("m", 10, 10, "m")
	ensureUsage(warming)
	if _, present := warming.Output["usage"]; present {
		t.Error("a model_warming control result must not gain a usage object")
	}
	failed := &JobResult{Status: JobStatusFailure, Output: map[string]any{"error": "x"}}
	ensureUsage(failed)
	if _, present := failed.Output["usage"]; present {
		t.Error("a failure must not gain a usage object")
	}
}
