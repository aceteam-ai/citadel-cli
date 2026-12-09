package worker

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/aep"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

type reasoningRecordingStream struct {
	MockStreamWriter
	reasoningChunks []string
}

func (w *reasoningRecordingStream) WriteReasoningChunk(content string, _ int) error {
	w.reasoningChunks = append(w.reasoningChunks, content)
	return nil
}

func TestReasoningChunksStayOutOfAnswerStream(t *testing.T) {
	h := NewLLMInferenceHandler()
	underlying := &reasoningRecordingStream{}
	stream := &clockStreamWriter{StreamWriter: underlying}
	frames := "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think \"}}]}\n" +
		"data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"more\"}}]}\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"Answer\"},\"finish_reason\":\"stop\"}]}\n" +
		"data: [DONE]\n"
	result, err := h.streamChatCompletions(stream, strings.NewReader(frames))
	if err != nil || result == nil {
		t.Fatalf("result=%v err=%v", result, err)
	}
	if got := strings.Join(underlying.chunks, ""); got != "Answer" {
		t.Fatalf("answer chunks=%q, want Answer", got)
	}
	if got := strings.Join(underlying.reasoningChunks, ""); got != "think more" {
		t.Fatalf("reasoning chunks=%q, want think more", got)
	}
	if got := result.Output["reasoning_content"]; got != "think more" {
		t.Fatalf("terminal reasoning=%v, want think more", got)
	}
}

func TestOllamaReasoningChunksStayOutOfAnswerStream(t *testing.T) {
	h := NewLLMInferenceHandler()
	underlying := &reasoningRecordingStream{}
	stream := &clockStreamWriter{StreamWriter: underlying}
	frames := "{\"message\":{\"thinking\":\"think\"},\"done\":false}\n" +
		"{\"message\":{\"content\":\"Answer\"},\"done\":true}\n"
	result, err := h.streamOllamaChat(stream, strings.NewReader(frames))
	if err != nil || result == nil {
		t.Fatalf("result=%v err=%v", result, err)
	}
	if got := strings.Join(underlying.chunks, ""); got != "Answer" {
		t.Fatalf("answer chunks=%q, want Answer", got)
	}
	if got := strings.Join(underlying.reasoningChunks, ""); got != "think" {
		t.Fatalf("reasoning chunks=%q, want think", got)
	}
	if got := result.Output["reasoning_content"]; got != "think" {
		t.Fatalf("terminal reasoning=%v, want think", got)
	}
}

func TestAbsentReasoningKeyStaysAbsent(t *testing.T) {
	h := NewLLMInferenceHandler()
	openAI := `{"choices":[{"message":{"content":"Answer"},"finish_reason":"stop"}]}`
	openAIStream := "data: {\"choices\":[{\"delta\":{\"content\":\"Answer\"},\"finish_reason\":\"stop\"}]}\n" +
		"data: [DONE]\n"
	ollama := `{"message":{"content":"Answer"},"done":true}`
	ollamaStream := "{\"message\":{\"content\":\"Answer\"},\"done\":true}\n"
	for _, tc := range []struct {
		name string
		run  func(StreamWriter) (*JobResult, error)
	}{
		{"openai buffered", func(stream StreamWriter) (*JobResult, error) {
			return h.bufferedChatCompletions(stream, strings.NewReader(openAI))
		}},
		{"openai streaming", func(stream StreamWriter) (*JobResult, error) {
			return h.streamChatCompletions(stream, strings.NewReader(openAIStream))
		}},
		{"ollama buffered", func(stream StreamWriter) (*JobResult, error) {
			return h.bufferedOllamaChat(stream, strings.NewReader(ollama))
		}},
		{"ollama streaming", func(stream StreamWriter) (*JobResult, error) {
			return h.streamOllamaChat(stream, strings.NewReader(ollamaStream))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := tc.run(&MockStreamWriter{})
			if err != nil || result == nil {
				t.Fatalf("result=%v err=%v", result, err)
			}
			if result.Output["content"] != "Answer" {
				t.Errorf("content=%v, want Answer", result.Output["content"])
			}
			if _, present := result.Output["reasoning_content"]; present {
				t.Errorf("reasoning_content must be absent: %+v", result.Output)
			}
		})
	}
}

func TestReasoningEffortPrecedence(t *testing.T) {
	if got := supportedReasoningEffort(&jobs.LLMInferencePayload{ReasoningEffort: "high"}); got != "high" {
		t.Fatalf("effort=%q, want high", got)
	}
	disabled := false
	if got := supportedReasoningEffort(&jobs.LLMInferencePayload{Think: &disabled, ReasoningEffort: "high"}); got != "" {
		t.Fatalf("effort=%q, want explicit think:false to win", got)
	}
	if got := supportedReasoningEffort(&jobs.LLMInferencePayload{ReasoningEffort: "unbounded"}); got != "" {
		t.Fatalf("effort=%q, want unsupported value rejected", got)
	}
}

func TestReasoningEffortReachesEngine(t *testing.T) {
	for _, tc := range []struct {
		backend string
		field   string
	}{
		{backend: "ollama", field: "think"},
		{backend: "vllm", field: "reasoning_effort"},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			var request map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				if r.URL.Path == "/api/ps" {
					// Not this test's subject; a failed residency probe falls through
					// to the normal path (citadel-cli#1568).
					http.NotFound(w, r)
					return
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode engine request: %v", err)
				}
				if tc.backend == "ollama" {
					_, _ = w.Write([]byte(`{"message":{"content":"Answer","thinking":"thought"},"done":true}`))
				} else {
					_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Answer","reasoning_content":"thought"},"finish_reason":"stop"}]}`))
				}
			}))
			defer server.Close()
			h := NewLLMInferenceHandler()
			h.baseURLs[tc.backend] = server.URL
			job := &Job{
				ID:   "reasoning-effort-" + tc.backend,
				Type: JobTypeLLMInference,
				Payload: map[string]any{
					"model": "qwen3.5:9b", "backend": tc.backend,
					"messages":         []map[string]any{{"role": "user", "content": "hi"}},
					"reasoning_effort": "high",
				},
			}
			result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
			if err != nil || result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result=%v err=%v", result, err)
			}
			if request[tc.field] != "high" {
				t.Errorf("engine %s = %v, want high", tc.field, request[tc.field])
			}
			if result.Output["content"] != "Answer" || result.Output["reasoning_content"] != "thought" {
				t.Errorf("result = %+v, want separate answer and reasoning", result.Output)
			}
		})
	}
}

// TestLLMInferenceHandler_CanHandle asserts the handler only claims the
// "llm_inference" job type (issue #590).
// TestAEPSigningStoreDir_PureFunctionOfNodeConfigDir pins that
// aepSigningStoreDir is a deterministic, side-effect-free function of its
// input: the same nodeConfigDir always yields the same signing-store
// directory, and it is rooted at "<nodeConfigDir>/identity" -- i.e. it is a
// child of whatever network.GetNodeConfigDir() resolves to, not a
// hardcoded/absolute path of its own.
func TestAEPSigningStoreDir_PureFunctionOfNodeConfigDir(t *testing.T) {
	converged := filepath.Join(string(filepath.Separator), "var", "lib", "citadel-node")
	want := filepath.Join(converged, "identity")

	if got := aepSigningStoreDir(converged); got != want {
		t.Errorf("aepSigningStoreDir(%q) = %q, want %q", converged, got, want)
	}
	// Deterministic across repeated calls.
	if got1, got2 := aepSigningStoreDir(converged), aepSigningStoreDir(converged); got1 != got2 {
		t.Errorf("aepSigningStoreDir is not deterministic: %q vs %q", got1, got2)
	}
}

// TestDefaultAEPSigner_MachineConvergentAcrossInvocationContexts is the
// coordinator-requested regression pin for the invoker-scoping hazard: it
// proves that TWO independently-constructed nodeidentity.Store instances,
// each standing in for a DIFFERENT invocation context (e.g. `citadel init`
// run interactively vs. `citadel work` run under systemd-root) that both
// legitimately resolve network.GetNodeConfigDir() to the SAME converged
// directory (that convergence property is network.GetNodeConfigDir()'s own
// job, and is pinned by internal/network's own tests -- not re-tested here),
// load/create the IDENTICAL signing key rather than two different ones.
//
// Before this fix, the default signer was nodeidentity.Default() -- rooted
// at invoker-scoped platform.ConfigDir() -- so this same test, run against
// that default, would NOT hold: two different invocation contexts (e.g. a
// non-root interactive shell vs. a root/systemd context) resolve DIFFERENT
// platform.ConfigDir() paths and would silently generate two different
// keypairs.
func TestDefaultAEPSigner_MachineConvergentAcrossInvocationContexts(t *testing.T) {
	convergedNodeConfigDir := t.TempDir() // stands in for network.GetNodeConfigDir()'s converged result

	// Context A: e.g. `citadel init`, run interactively.
	storeA := nodeidentity.New(aepSigningStoreDir(convergedNodeConfigDir))
	keyA, err := storeA.GetOrCreateKey()
	if err != nil {
		t.Fatalf("context A GetOrCreateKey: %v", err)
	}

	// Context B: e.g. `citadel work`, run under systemd-root. A DIFFERENT
	// Store instance, but constructed from the SAME converged directory --
	// exactly what defaultAEPSigner() does via network.GetNodeConfigDir()
	// in each process.
	storeB := nodeidentity.New(aepSigningStoreDir(convergedNodeConfigDir))
	keyB, err := storeB.GetOrCreateKey()
	if err != nil {
		t.Fatalf("context B GetOrCreateKey: %v", err)
	}

	if keyA.D.Cmp(keyB.D) != 0 {
		t.Fatalf("two invocation contexts resolving the same converged node config dir loaded DIFFERENT signing keys -- machine-convergence broken")
	}

	fpA, err := storeA.PublicKeyFingerprint()
	if err != nil {
		t.Fatalf("context A PublicKeyFingerprint: %v", err)
	}
	fpB, err := storeB.PublicKeyFingerprint()
	if err != nil {
		t.Fatalf("context B PublicKeyFingerprint: %v", err)
	}
	if fpA != fpB {
		t.Fatalf("fingerprints diverged across invocation contexts: %q vs %q", fpA, fpB)
	}
}

// TestNewLLMInferenceHandler_SignerIsMachineConvergentNotInvokerScoped pins
// the constructor wiring itself: NewLLMInferenceHandler's default signer
// must be rooted at network.GetNodeConfigDir(), NOT at
// nodeidentity.Default()'s invoker-scoped platform.ConfigDir() (which
// cmd/device.go's separate device-mode flow still legitimately uses).
func TestNewLLMInferenceHandler_SignerIsMachineConvergentNotInvokerScoped(t *testing.T) {
	h := NewLLMInferenceHandler()
	store, ok := h.signer.(*nodeidentity.Store)
	if !ok {
		t.Fatalf("h.signer = %T, want *nodeidentity.Store", h.signer)
	}

	want := aepSigningStoreDir(network.GetNodeConfigDir())
	if store.Dir() != want {
		t.Errorf("default signer store dir = %q, want %q (network.GetNodeConfigDir()-rooted)", store.Dir(), want)
	}

	invokerScoped := filepath.Join(platform.ConfigDir(), "identity")
	if store.Dir() == invokerScoped && want != invokerScoped {
		t.Errorf("default signer store dir unexpectedly matches nodeidentity.Default()'s invoker-scoped path %q", invokerScoped)
	}
}

// TestDefaultAEPSigner_SameConvergentStoreAsCSRPath pins K-A end to end
// (docs/design-trust-receipt-v2.md §4, aceteam#8253): the AEP receipt signer
// and the CSR/enrollment path (cmd/init.go, cmd/device.go) both construct
// nodeidentity.Convergent(network.GetNodeConfigDir()), so they resolve the
// SAME key file — the prerequisite for a receipt's public_key_fingerprint to
// match a fabric_node_certs row. Compares resolved dirs only (no filesystem
// I/O, so this never touches the real host's identity key).
func TestDefaultAEPSigner_SameConvergentStoreAsCSRPath(t *testing.T) {
	signer, ok := defaultAEPSigner().(*nodeidentity.Store)
	if !ok {
		t.Fatalf("defaultAEPSigner() = %T, want *nodeidentity.Store", defaultAEPSigner())
	}
	// Exactly what cmd/init.go:ensureNodeIdentity and cmd/device.go construct.
	csrPath := nodeidentity.Convergent(network.GetNodeConfigDir())
	if signer.Dir() != csrPath.Dir() {
		t.Fatalf("signer store dir %q != CSR path store dir %q — receipts could never verify", signer.Dir(), csrPath.Dir())
	}
}

func TestLLMInferenceHandler_CanHandle(t *testing.T) {
	h := NewLLMInferenceHandler()
	if !h.CanHandle(JobTypeLLMInference) {
		t.Errorf("CanHandle(%q) = false, want true", JobTypeLLMInference)
	}
	for _, other := range []string{"SHELL_COMMAND", "embedding", "VLLM_INFERENCE", ""} {
		if h.CanHandle(other) {
			t.Errorf("CanHandle(%q) = true, want false", other)
		}
	}
}

// newChatCompletionsServer returns an httptest server that emits the given SSE
// frames verbatim (each already a full "data: ..." line) at /v1/chat/completions.
// It records the last request path so routing can be asserted.
func newChatCompletionsServer(t *testing.T, frames []string, lastPath *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A serving engine answers its readiness endpoint (citadel-cli#680); the
		// handler now probes before proxying.
		if serveReadinessProbe(w, r) {
			return
		}
		if lastPath != nil {
			*lastPath = r.URL.Path
		}
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range frames {
			_, _ = w.Write([]byte(f + "\n"))
		}
	}))
}

// TestLLMInferenceHandler_ChatStreaming drives a streaming chat request through
// the bonsai backend (routes to /v1/chat/completions with no readiness poll) and
// asserts the SSE deltas are forwarded as chunks and accumulated into the final
// JobResult.Output. NOTE: the handler intentionally does NOT call WriteEnd — the
// Runner does that with result.Output (runner.go), so the streaming test asserts
// the WriteChunk captures plus the returned Output.content, not a WriteEnd call.
func TestLLMInferenceHandler_ChatStreaming(t *testing.T) {
	frames := []string{
		`data: {"choices":[{"delta":{"content":"Hello"}}]}`,
		`data: {"choices":[{"delta":{"content":", world"}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
	}
	var gotPath string
	ts := newChatCompletionsServer(t, frames, &gotPath)
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["bonsai"] = ts.URL

	job := &Job{
		ID:   "job-1",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":   "bonsai-27b",
			"backend": "bonsai",
			"stream":  true,
			"messages": []map[string]any{
				{"role": "user", "content": "hi"},
			},
		},
	}
	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), job, stream)
	if err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("Execute result = %+v, want success", result)
	}
	if gotPath != "/v1/chat/completions" {
		t.Errorf("request path = %q, want /v1/chat/completions", gotPath)
	}
	wantChunks := []string{"Hello", ", world"}
	if strings.Join(stream.chunks, "|") != strings.Join(wantChunks, "|") {
		t.Errorf("chunks = %v, want %v", stream.chunks, wantChunks)
	}
	if got, _ := result.Output["content"].(string); got != "Hello, world" {
		t.Errorf("Output content = %q, want %q", got, "Hello, world")
	}
	if got, _ := result.Output["finish_reason"].(string); got != "stop" {
		t.Errorf("Output finish_reason = %q, want %q", got, "stop")
	}
}

// A thinking-only stream must never promote private reasoning to answer content.
func TestLLMInferenceHandler_ChatStreamingReasoningFallback(t *testing.T) {
	frames := []string{
		`data: {"choices":[{"delta":{"reasoning_content":"thinking hard..."}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"length"}]}`,
		`data: [DONE]`,
	}
	ts := newChatCompletionsServer(t, frames, nil)
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["bonsai"] = ts.URL

	job := &Job{
		ID:   "job-reason",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "bonsai-27b",
			"backend":  "bonsai",
			"stream":   true,
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		},
	}
	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), job, stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := result.Output["content"].(string); got != "" {
		t.Errorf("Output content = %q, want no answer", got)
	}
	if got, _ := result.Output["reasoning_content"].(string); got != "thinking hard..." {
		t.Errorf("reasoning_content = %q, want the reasoning", got)
	}
	if len(stream.chunks) != 0 {
		t.Errorf("answer chunks = %v, want none", stream.chunks)
	}
	if got := result.Output["finish_reason"]; got != "length" {
		t.Errorf("finish_reason = %v, want length", got)
	}
}

// TestLLMInferenceHandler_BackendRouting asserts that both the bonsai and
// llamacpp backends resolve to the /v1/chat/completions path when the job
// carries messages, and that an unknown backend fails.
func TestLLMInferenceHandler_BackendRouting(t *testing.T) {
	// A non-streamed OpenAI chat-completions body (single buffered response).
	body := `{"choices":[{"message":{"content":"routed-ok"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`

	for _, backend := range []string{"bonsai", "llamacpp"} {
		t.Run(backend, func(t *testing.T) {
			var gotPath string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				gotPath = r.URL.Path
				if r.URL.Path != "/v1/chat/completions" {
					http.Error(w, "unexpected path", http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(body))
			}))
			defer ts.Close()

			h := NewLLMInferenceHandler()
			h.baseURLs[backend] = ts.URL

			job := &Job{
				ID:   "job-" + backend,
				Type: JobTypeLLMInference,
				Payload: map[string]any{
					"model":   "m",
					"backend": backend,
					"messages": []map[string]any{
						{"role": "user", "content": "hi"},
					},
				},
			}
			stream := &MockStreamWriter{}
			result, err := h.Execute(context.Background(), job, stream)
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, want success", result)
			}
			if gotPath != "/v1/chat/completions" {
				t.Errorf("%s routed to %q, want /v1/chat/completions", backend, gotPath)
			}
			if got, _ := result.Output["content"].(string); got != "routed-ok" {
				t.Errorf("content = %q, want routed-ok", got)
			}
			// The buffered path emits a single parity chunk before the end.
			if len(stream.chunks) != 1 || stream.chunks[0] != "routed-ok" {
				t.Errorf("chunks = %v, want [routed-ok]", stream.chunks)
			}
		})
	}

	t.Run("ollama messages route to /api/chat", func(t *testing.T) {
		// Regression for issue #6641: a chat request (messages, no prompt) to the
		// ollama backend previously hit /api/generate with an empty prompt, so
		// Ollama loaded the model and returned an empty response -> "No response
		// content" on the platform. It must route to /api/chat and return
		// message.content instead.
		body := `{"model":"llama3.2:1b","message":{"role":"assistant","content":"OK"},` +
			`"done":true,"prompt_eval_count":15,"eval_count":3}`
		var gotPath, gotPrompt string
		var sawMessages bool
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveReadinessProbe(w, r) {
				return
			}
			gotPath = r.URL.Path
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if _, ok := req["messages"]; ok {
				sawMessages = true
			}
			if p, ok := req["prompt"].(string); ok {
				gotPrompt = p
			}
			if r.URL.Path != "/api/chat" {
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()

		h := NewLLMInferenceHandler()
		h.baseURLs["ollama"] = ts.URL

		job := &Job{
			ID:   "job-ollama-chat",
			Type: JobTypeLLMInference,
			Payload: map[string]any{
				"model":    "llama3.2:1b",
				"backend":  "ollama",
				"messages": []map[string]any{{"role": "user", "content": "Reply with exactly: OK"}},
			},
		}
		stream := &MockStreamWriter{}
		result, err := h.Execute(context.Background(), job, stream)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if result == nil || result.Status != JobStatusSuccess {
			t.Fatalf("result = %+v, want success", result)
		}
		if gotPath != "/api/chat" {
			t.Errorf("routed to %q, want /api/chat", gotPath)
		}
		if !sawMessages {
			t.Errorf("request did not carry messages")
		}
		if gotPrompt != "" {
			t.Errorf("request carried a prompt %q, want none", gotPrompt)
		}
		if got, _ := result.Output["content"].(string); got != "OK" {
			t.Errorf("content = %q, want OK", got)
		}
		if len(stream.chunks) != 1 || stream.chunks[0] != "OK" {
			t.Errorf("chunks = %v, want [OK]", stream.chunks)
		}
		usage, _ := result.Output["usage"].(map[string]any)
		if usage == nil {
			t.Fatalf("usage missing, want token counts")
		}
		if usage["prompt_tokens"] != 15 || usage["completion_tokens"] != 3 || usage["total_tokens"] != 18 {
			t.Errorf("usage = %v, want prompt=15 completion=3 total=18", usage)
		}
	})

	t.Run("ollama streaming chat routes to /api/chat", func(t *testing.T) {
		frames := []string{
			`{"message":{"role":"assistant","content":"Hel"},"done":false}`,
			`{"message":{"role":"assistant","content":"lo"},"done":false}`,
			`{"message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":9,"eval_count":2}`,
		}
		var gotPath string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveReadinessProbe(w, r) {
				return
			}
			gotPath = r.URL.Path
			if r.URL.Path != "/api/chat" {
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
				return
			}
			for _, f := range frames {
				_, _ = w.Write([]byte(f + "\n"))
			}
		}))
		defer ts.Close()

		h := NewLLMInferenceHandler()
		h.baseURLs["ollama"] = ts.URL

		job := &Job{
			ID:   "job-ollama-chat-stream",
			Type: JobTypeLLMInference,
			Payload: map[string]any{
				"model":    "llama3.2:1b",
				"backend":  "ollama",
				"stream":   true,
				"messages": []map[string]any{{"role": "user", "content": "hi"}},
			},
		}
		stream := &MockStreamWriter{}
		result, err := h.Execute(context.Background(), job, stream)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if result == nil || result.Status != JobStatusSuccess {
			t.Fatalf("result = %+v, want success", result)
		}
		if gotPath != "/api/chat" {
			t.Errorf("routed to %q, want /api/chat", gotPath)
		}
		if strings.Join(stream.chunks, "|") != "Hel|lo" {
			t.Errorf("chunks = %v, want [Hel lo]", stream.chunks)
		}
		if got, _ := result.Output["content"].(string); got != "Hello" {
			t.Errorf("content = %q, want Hello", got)
		}
		usage, _ := result.Output["usage"].(map[string]any)
		if usage == nil || usage["prompt_tokens"] != 9 || usage["completion_tokens"] != 2 {
			t.Errorf("usage = %v, want prompt=9 completion=2", usage)
		}
	})

	t.Run("ollama prompt still routes to /api/generate", func(t *testing.T) {
		var gotPath string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveReadinessProbe(w, r) {
				return
			}
			gotPath = r.URL.Path
			if r.URL.Path != "/api/generate" {
				http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(`{"response":"generated"}`))
		}))
		defer ts.Close()

		h := NewLLMInferenceHandler()
		h.baseURLs["ollama"] = ts.URL

		job := &Job{
			ID:   "job-ollama-generate",
			Type: JobTypeLLMInference,
			Payload: map[string]any{
				"model":   "llama3.2:1b",
				"backend": "ollama",
				"prompt":  "hi",
			},
		}
		result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if result == nil || result.Status != JobStatusSuccess {
			t.Fatalf("result = %+v, want success", result)
		}
		if gotPath != "/api/generate" {
			t.Errorf("routed to %q, want /api/generate", gotPath)
		}
		if got, _ := result.Output["content"].(string); got != "generated" {
			t.Errorf("content = %q, want generated", got)
		}
	})

	t.Run("unknown backend fails", func(t *testing.T) {
		h := NewLLMInferenceHandler()
		job := &Job{
			ID:   "job-unknown",
			Type: JobTypeLLMInference,
			Payload: map[string]any{
				"model":   "m",
				"prompt":  "hi",
				"backend": "does-not-exist",
			},
		}
		result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if result == nil || result.Status != JobStatusFailure {
			t.Fatalf("result = %+v, want failure for unknown backend", result)
		}
		if !strings.Contains(result.Error.Error(), "unsupported backend") {
			t.Errorf("error = %v, want 'unsupported backend'", result.Error)
		}
	})
}

func TestLLMInferenceHandler_OllamaMultimodalImages(t *testing.T) {
	var gotReq struct {
		Messages []struct {
			Role    string   `json:"role"`
			Content string   `json:"content"`
			Images  []string `json:"images"`
		} `json:"messages"`
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/chat" {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"described"},"done":true}`))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL
	payload := &jobs.LLMInferencePayload{
		Model:   "vision-model",
		Backend: "ollama",
		Messages: []jobs.ChatMessage{
			{Role: "system", Content: json.RawMessage(`"describe images"`)},
			{
				Role: "user",
				Content: json.RawMessage(`[` +
					`{"type":"text","text":"first "},` +
					`{"type":"image_url","image_url":{"url":"data:image/png;base64,cG5nMQ=="}},` +
					`{"type":"text","text":"then second"},` +
					`{"type":"image_url","image_url":{"url":"data:image/jpeg;charset=binary;base64,anBlZzI"}}` +
					`]`),
			},
			{Role: "assistant", Content: json.RawMessage(`"prior reply"`)},
		},
	}

	result, err := h.executeOllamaChat(context.Background(), &MockStreamWriter{}, payload)
	if err != nil {
		t.Fatalf("executeOllamaChat error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if len(gotReq.Messages) != 3 {
		t.Fatalf("messages = %+v, want three messages in input order", gotReq.Messages)
	}
	if gotReq.Messages[0].Role != "system" || gotReq.Messages[0].Content != "describe images" || gotReq.Messages[0].Images != nil {
		t.Errorf("system message = %+v, want unchanged text and no images", gotReq.Messages[0])
	}
	if gotReq.Messages[1].Role != "user" || gotReq.Messages[1].Content != "first then second" {
		t.Errorf("multimodal message = %+v, want concatenated text in place", gotReq.Messages[1])
	}
	wantImages := []string{"cG5nMQ==", "anBlZzI"}
	if len(gotReq.Messages[1].Images) != len(wantImages) {
		t.Fatalf("images = %#v, want %#v", gotReq.Messages[1].Images, wantImages)
	}
	for i := range wantImages {
		if gotReq.Messages[1].Images[i] != wantImages[i] {
			t.Errorf("images[%d] = %q, want %q", i, gotReq.Messages[1].Images[i], wantImages[i])
		}
	}
	if gotReq.Messages[2].Role != "assistant" || gotReq.Messages[2].Content != "prior reply" || gotReq.Messages[2].Images != nil {
		t.Errorf("assistant message = %+v, want unchanged text and no images", gotReq.Messages[2])
	}
}

func TestLLMInferenceHandler_OllamaRejectsInvalidImageURLs(t *testing.T) {
	tests := []struct {
		name        string
		content     string
		wantMessage string
	}{
		{
			name:        "remote URL",
			content:     `[{"type":"image_url","image_url":{"url":"https://example.com/private.png"}}]`,
			wantMessage: "remote image URLs are not allowed",
		},
		{
			name:        "missing comma",
			content:     `[{"type":"image_url","image_url":{"url":"data:image/png;base64"}}]`,
			wantMessage: "missing comma separator",
		},
		{
			name:        "not base64",
			content:     `[{"type":"image_url","image_url":{"url":"data:image/png,plain"}}]`,
			wantMessage: "must use base64 encoding",
		},
		{
			name:        "non-image media type",
			content:     `[{"type":"image_url","image_url":{"url":"data:text/plain;base64,dGV4dA=="}}]`,
			wantMessage: "valid image type",
		},
		{
			name:        "empty payload",
			content:     `[{"type":"image_url","image_url":{"url":"data:image/png;base64,"}}]`,
			wantMessage: "empty base64 payload",
		},
		{
			name:        "malformed base64",
			content:     `[{"type":"image_url","image_url":{"url":"data:image/png;base64,not%%%base64"}}]`,
			wantMessage: "invalid base64",
		},
		{
			name:        "missing image URL object",
			content:     `[{"type":"image_url"}]`,
			wantMessage: "is missing a URL",
		},
		{
			name:        "malformed content parts",
			content:     `[{"type":"image_url","image_url":"wrong-shape"}]`,
			wantMessage: "invalid content-parts array",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				_, _ = w.Write([]byte(`{"message":{"content":"should not run"},"done":true}`))
			}))
			defer ts.Close()

			h := NewLLMInferenceHandler()
			h.baseURLs["ollama"] = ts.URL
			payload := &jobs.LLMInferencePayload{
				Model:    "vision-model",
				Backend:  "ollama",
				Messages: []jobs.ChatMessage{{Role: "user", Content: json.RawMessage(tc.content)}},
			}
			result, err := h.executeOllamaChat(context.Background(), &MockStreamWriter{}, payload)
			if err != nil {
				t.Fatalf("executeOllamaChat returned transport error: %v", err)
			}
			if result == nil || result.Status != JobStatusFailure || result.Error == nil {
				t.Fatalf("result = %+v, want validation failure", result)
			}
			if !strings.Contains(result.Error.Error(), tc.wantMessage) {
				t.Errorf("error = %q, want substring %q", result.Error, tc.wantMessage)
			}
			if strings.Contains(result.Error.Error(), "private.png") || strings.Contains(result.Error.Error(), "not%%%base64") {
				t.Errorf("error leaked image URL/payload: %q", result.Error)
			}
			if requests != 0 {
				t.Errorf("engine requests = %d, want zero for invalid image input", requests)
			}
		})
	}
}

// TestPromptTextFromPayload_NilSafe pins that the grounding guardrail's input
// extraction never panics on a nil or empty payload — a defensive edge case
// with no HTTP round-trip needed, since it's a pure function of the payload.
func TestPromptTextFromPayload_NilSafe(t *testing.T) {
	if got := promptTextFromPayload(nil); got != "" {
		t.Errorf("nil payload: got %q, want empty string", got)
	}
	empty := &jobs.LLMInferencePayload{}
	if got := promptTextFromPayload(empty); got != "" {
		t.Errorf("empty payload: got %q, want empty string", got)
	}
	withPrompt := &jobs.LLMInferencePayload{Prompt: "hello"}
	if got := promptTextFromPayload(withPrompt); got != "hello" {
		t.Errorf("prompt payload: got %q, want %q", got, "hello")
	}
}

// TestLLMInferenceHandler_GroundingGuardrailGate pins the opt-in contract for
// the on-node grounding guardrail (citadel #8253, guardrail half) at its one
// wired integration point, bufferedChatCompletions:
//   - CITADEL_GROUNDING_GUARDRAIL unset (default): the output map has NO
//     "grounding" key at all — byte-identical to before the guardrail existed.
//   - CITADEL_GROUNDING_GUARDRAIL=1: the output carries a "grounding" receipt
//     shaped {grounded, score, claims_checked, flagged}, and a genuinely
//     fabricated statistic (a number in the reply absent from the request) is
//     flagged.
func TestLLMInferenceHandler_GroundingGuardrailGate(t *testing.T) {
	// The reply fabricates "68%" — nothing numeric appears in the request
	// messages, mirroring the motivating incident (internal/trust's
	// TestCheckGrounding_FabricatedPercentages_Flagged pins the extraction
	// logic itself; this test only pins that the worker wires it in/out
	// correctly under the env gate).
	body := `{"choices":[{"message":{"content":"68% of respondents agreed."},"finish_reason":"stop"}]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	newJob := func() *Job {
		return &Job{
			ID:   "job-grounding",
			Type: JobTypeLLMInference,
			Payload: map[string]any{
				"model":   "m",
				"backend": "bonsai",
				"messages": []map[string]any{
					{"role": "user", "content": "Summarize: a majority of respondents agreed."},
				},
			},
		}
	}

	t.Run("disabled by default: no grounding key", func(t *testing.T) {
		h := NewLLMInferenceHandler()
		h.baseURLs["bonsai"] = ts.URL
		result, err := h.Execute(context.Background(), newJob(), &MockStreamWriter{})
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if result == nil || result.Status != JobStatusSuccess {
			t.Fatalf("result = %+v, want success", result)
		}
		if _, present := result.Output["grounding"]; present {
			t.Errorf("Output = %+v, want no \"grounding\" key when disabled", result.Output)
		}
	})

	t.Run("enabled: flags the fabricated percentage", func(t *testing.T) {
		t.Setenv(groundingGuardrailEnvVar, "1")
		h := NewLLMInferenceHandler()
		h.baseURLs["bonsai"] = ts.URL
		result, err := h.Execute(context.Background(), newJob(), &MockStreamWriter{})
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if result == nil || result.Status != JobStatusSuccess {
			t.Fatalf("result = %+v, want success", result)
		}
		grounding, ok := result.Output["grounding"].(map[string]any)
		if !ok {
			t.Fatalf("Output[\"grounding\"] = %#v (%T), want map[string]any", result.Output["grounding"], result.Output["grounding"])
		}
		if grounded, _ := grounding["grounded"].(bool); grounded {
			t.Errorf("grounding[\"grounded\"] = %v, want false (68%% is fabricated)", grounded)
		}
		if checked, _ := grounding["claims_checked"].(int); checked != 1 {
			t.Errorf("grounding[\"claims_checked\"] = %v, want 1", grounding["claims_checked"])
		}
		flagged, ok := grounding["flagged"].([]map[string]any)
		if !ok || len(flagged) != 1 {
			t.Fatalf("grounding[\"flagged\"] = %#v, want one flagged claim", grounding["flagged"])
		}
		if flagged[0]["value"] != "68%" {
			t.Errorf("flagged claim value = %v, want \"68%%\"", flagged[0]["value"])
		}
	})
}

// fakeAEPSigner is an in-memory ECDSA signer implementing aep.Signer, used to
// keep AEP receipt-signing tests hermetic -- unlike nodeidentity.Default()
// (the production default), it never touches the real host's
// platform.ConfigDir()/identity directory.
type fakeAEPSigner struct {
	key *ecdsa.PrivateKey
}

func newFakeAEPSigner(t *testing.T) *fakeAEPSigner {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return &fakeAEPSigner{key: key}
}

func (f *fakeAEPSigner) Sign(payload []byte) ([]byte, error) {
	digest := sha256.Sum256(payload)
	return ecdsa.SignASN1(rand.Reader, f.key, digest[:])
}

func (f *fakeAEPSigner) PublicKeyFingerprint() (string, error) {
	der, err := x509.MarshalPKIXPublicKey(&f.key.PublicKey)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// TestLLMInferenceHandler_SignAEPReceiptsGate pins the opt-in contract for
// the signed AEP receipt (aceteam #8253, the signing half deferred at
// citadel#847's merge -- docs/design-node-identity-receipts.md):
//   - CITADEL_GROUNDING_GUARDRAIL off (regardless of CITADEL_SIGN_AEP_RECEIPTS):
//     byte-identical output to before this feature existed -- no "grounding",
//     no "aep_receipt".
//   - CITADEL_GROUNDING_GUARDRAIL on, CITADEL_SIGN_AEP_RECEIPTS off (the
//     citadel#847 shipped default): "grounding" attaches, "aep_receipt" does
//     NOT -- signing is a second, independent opt-in.
//   - Both on: "aep_receipt" attaches, shaped as designed, and its signature
//     verifies against the injected signer's own public key.
func TestLLMInferenceHandler_SignAEPReceiptsGate(t *testing.T) {
	body := `{"choices":[{"message":{"content":"the answer is 42."},"finish_reason":"stop"}]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	newJob := func() *Job {
		return &Job{
			ID:   "job-aep-1",
			Type: JobTypeLLMInference,
			Payload: map[string]any{
				"model":   "bonsai-27b",
				"backend": "bonsai",
				"messages": []map[string]any{
					{"role": "user", "content": "what is the answer?"},
				},
			},
		}
	}

	t.Run("both off: no grounding, no aep_receipt", func(t *testing.T) {
		h := NewLLMInferenceHandler().WithSigner(newFakeAEPSigner(t)).WithFabricNodeIDResolver(func() string { return "" })
		h.baseURLs["bonsai"] = ts.URL
		result, err := h.Execute(context.Background(), newJob(), &MockStreamWriter{})
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if _, present := result.Output["grounding"]; present {
			t.Errorf("Output = %+v, want no grounding key", result.Output)
		}
		if _, present := result.Output["aep_receipt"]; present {
			t.Errorf("Output = %+v, want no aep_receipt key", result.Output)
		}
	})

	t.Run("grounding on, signing off: grounding attaches, aep_receipt does not", func(t *testing.T) {
		t.Setenv(groundingGuardrailEnvVar, "1")
		h := NewLLMInferenceHandler().WithSigner(newFakeAEPSigner(t)).WithFabricNodeIDResolver(func() string { return "" })
		h.baseURLs["bonsai"] = ts.URL
		result, err := h.Execute(context.Background(), newJob(), &MockStreamWriter{})
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if _, present := result.Output["grounding"]; !present {
			t.Errorf("Output = %+v, want a grounding key", result.Output)
		}
		if _, present := result.Output["aep_receipt"]; present {
			t.Errorf("Output = %+v, want no aep_receipt key when signing is off", result.Output)
		}
	})

	t.Run("signing on but grounding off: aep_receipt does not attach either", func(t *testing.T) {
		// Signing rides INSIDE the grounding gate (it signs the
		// GroundingResult) -- CITADEL_SIGN_AEP_RECEIPTS alone, without the
		// guardrail itself on, must be a no-op.
		t.Setenv(signAEPReceiptsEnvVar, "1")
		h := NewLLMInferenceHandler().WithSigner(newFakeAEPSigner(t)).WithFabricNodeIDResolver(func() string { return "" })
		h.baseURLs["bonsai"] = ts.URL
		result, err := h.Execute(context.Background(), newJob(), &MockStreamWriter{})
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if _, present := result.Output["grounding"]; present {
			t.Errorf("Output = %+v, want no grounding key", result.Output)
		}
		if _, present := result.Output["aep_receipt"]; present {
			t.Errorf("Output = %+v, want no aep_receipt key when grounding is off", result.Output)
		}
	})

	t.Run("both on: aep_receipt attaches and verifies", func(t *testing.T) {
		t.Setenv(groundingGuardrailEnvVar, "1")
		t.Setenv(signAEPReceiptsEnvVar, "1")
		signer := newFakeAEPSigner(t)
		h := NewLLMInferenceHandler().WithSigner(signer).WithFabricNodeIDResolver(func() string { return "" })
		h.baseURLs["bonsai"] = ts.URL

		job := newJob()
		result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if _, present := result.Output["grounding"]; !present {
			t.Fatalf("Output = %+v, want a grounding key", result.Output)
		}

		raw, present := result.Output["aep_receipt"]
		if !present {
			t.Fatalf("Output = %+v, want an aep_receipt key", result.Output)
		}
		// MUST be a plain map[string]any, not *aep.AEPReceiptV2 -- Output
		// crosses the wire via StreamWriter/Redis/API serialization
		// elsewhere in the worker, so a typed Go pointer attached here would
		// be the only one of its kind in this map. Proving json.Marshal
		// produces the expected wire shape (not just that the in-process Go
		// value looks right) is the point of this assertion.
		receiptMap, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("aep_receipt = %#v (%T), want map[string]any", raw, raw)
		}
		wireBytes, err := json.Marshal(result.Output)
		if err != nil {
			t.Fatalf("json.Marshal(result.Output): %v", err)
		}
		var wire struct {
			AEPReceipt aep.AEPReceiptV2 `json:"aep_receipt"`
		}
		if err := json.Unmarshal(wireBytes, &wire); err != nil {
			t.Fatalf("json.Unmarshal wire bytes: %v", err)
		}
		receipt := &wire.AEPReceipt

		if receipt.ReceiptVersion != aep.ReceiptVersionV2 {
			t.Errorf("receipt.ReceiptVersion = %q, want %q", receipt.ReceiptVersion, aep.ReceiptVersionV2)
		}
		if receiptMap["receipt_version"] != "2" {
			t.Errorf(`receiptMap["receipt_version"] = %v, want the string "2"`, receiptMap["receipt_version"])
		}
		if receipt.JobID != job.ID {
			t.Errorf("receipt.JobID = %q, want %q", receipt.JobID, job.ID)
		}
		if receipt.Engine != "bonsai" {
			t.Errorf("receipt.Engine = %q, want bonsai", receipt.Engine)
		}
		if receipt.Model != "bonsai-27b" {
			t.Errorf("receipt.Model = %q, want bonsai-27b", receipt.Model)
		}
		// output_sha256 binds the exact content ("the answer is 42.") the
		// engine returned, in the sha256:hex shape the backend's
		// _expected_output_sha256 recomputes.
		if want := sha256Hex("the answer is 42."); receipt.OutputSHA256 != want {
			t.Errorf("receipt.OutputSHA256 = %q, want %q", receipt.OutputSHA256, want)
		}
		if receipt.PolicyHash != aep.EmptyPolicyHash {
			t.Errorf("receipt.PolicyHash = %q, want the interim empty-policy hash %q", receipt.PolicyHash, aep.EmptyPolicyHash)
		}
		if receipt.VerdictHash == "" || receipt.Action == "" {
			t.Errorf("receipt verdict fields empty: action=%q verdict_hash=%q", receipt.Action, receipt.VerdictHash)
		}
		wantFP, _ := signer.PublicKeyFingerprint()
		if receipt.NodeID != wantFP {
			t.Errorf("receipt.NodeID = %q, want the signer's own fingerprint %q (no fabric node ID configured in this test)", receipt.NodeID, wantFP)
		}
		if receipt.PublicKeyFingerprint != wantFP {
			t.Errorf("receipt.PublicKeyFingerprint = %q, want %q", receipt.PublicKeyFingerprint, wantFP)
		}
		if receiptMap["job_id"] != job.ID {
			t.Errorf(`receiptMap["job_id"] = %v, want %q (snake_case wire key)`, receiptMap["job_id"], job.ID)
		}

		sigDER, err := base64.StdEncoding.DecodeString(receipt.Signature)
		if err != nil {
			t.Fatalf("decode signature: %v", err)
		}
		digest := sha256.Sum256(aep.CanonicalizeV2(receipt))
		if !ecdsa.VerifyASN1(&signer.key.PublicKey, digest[:], sigDER) {
			t.Errorf("receipt signature does not verify against the signer's own public key")
		}
	})
}

// failingAEPSigner always errors, used to pin the fail-open contract: a
// signing failure must never fail the job or drop the "content"/"grounding"
// fields already computed -- only the aep_receipt attachment is skipped.
type failingAEPSigner struct{}

func (failingAEPSigner) Sign([]byte) ([]byte, error) {
	return nil, errFakeSignerBoom
}

func (failingAEPSigner) PublicKeyFingerprint() (string, error) {
	return "", errFakeSignerBoom
}

var errFakeSignerBoom = fmt.Errorf("fake signer: boom")

// TestLLMInferenceHandler_SignAEPReceiptFailsOpen pins that a signing failure
// (e.g. the node's key is unavailable) never fails the job or drops content
// already computed -- only the aep_receipt attachment is skipped. This is
// the "signing must never break inference" contract stated in
// bufferedChatCompletions' doc comment.
func TestLLMInferenceHandler_SignAEPReceiptFailsOpen(t *testing.T) {
	body := `{"choices":[{"message":{"content":"the answer is 42."},"finish_reason":"stop"}]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	t.Setenv(groundingGuardrailEnvVar, "1")
	t.Setenv(signAEPReceiptsEnvVar, "1")

	h := NewLLMInferenceHandler().
		WithSigner(failingAEPSigner{}).
		WithFabricNodeIDResolver(func() string { return "" })
	h.baseURLs["bonsai"] = ts.URL

	var loggedCalls int
	h.aepLogf = func(format string, args ...any) { loggedCalls++ }

	job := &Job{
		ID:   "job-fail-open",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "bonsai-27b",
			"backend":  "bonsai",
			"messages": []map[string]any{{"role": "user", "content": "what is the answer?"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success even when signing fails", result)
	}
	if got, _ := result.Output["content"].(string); got != "the answer is 42." {
		t.Errorf("content = %q, want the answer to still be present", got)
	}
	if _, present := result.Output["grounding"]; !present {
		t.Errorf("Output = %+v, want the grounding key to still attach", result.Output)
	}
	if _, present := result.Output["aep_receipt"]; present {
		t.Errorf("Output = %+v, want no aep_receipt key when signing fails", result.Output)
	}
	if loggedCalls != 1 {
		t.Errorf("aepLogf called %d times, want exactly 1 (the signing failure logged, non-fatally)", loggedCalls)
	}
}

// TestLLMInferenceHandler_SignAEPReceiptRefuseGuardFailsOpen drives the REAL
// pipeline (CheckGrounding -> BuildVerdict -> BuildSignedReceiptV2) with a model
// name containing the canonical delimiter ("bonsai\nx"), which the
// refuse-to-sign guard rejects. The job must still succeed with content,
// grounding, and trust_verdict attached and only the aep_receipt skipped
// (fail-open on the guard, not just on a failing signer), with the refusal
// logged exactly once.
func TestLLMInferenceHandler_SignAEPReceiptRefuseGuardFailsOpen(t *testing.T) {
	body := `{"choices":[{"message":{"content":"the answer is 42."},"finish_reason":"stop"}]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	t.Setenv(groundingGuardrailEnvVar, "1")
	t.Setenv(signAEPReceiptsEnvVar, "1")

	h := NewLLMInferenceHandler().
		WithSigner(newFakeAEPSigner(t)). // a VALID signer -- the guard, not the key, is what refuses
		WithFabricNodeIDResolver(func() string { return "" })
	h.baseURLs["bonsai"] = ts.URL

	var loggedCalls int
	h.aepLogf = func(format string, args ...any) { loggedCalls++ }

	job := &Job{
		ID:   "job-refuse-guard",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "bonsai\nx", // newline in a canonical free-string field
			"backend":  "bonsai",
			"messages": []map[string]any{{"role": "user", "content": "what is the answer?"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success even when the guard refuses to sign", result)
	}
	if got, _ := result.Output["content"].(string); got != "the answer is 42." {
		t.Errorf("content = %q, want the answer to still be present", got)
	}
	if _, present := result.Output["grounding"]; !present {
		t.Errorf("Output = %+v, want the grounding key to still attach", result.Output)
	}
	if _, present := result.Output["trust_verdict"]; !present {
		t.Errorf("Output = %+v, want the trust_verdict to still attach", result.Output)
	}
	if _, present := result.Output["aep_receipt"]; present {
		t.Errorf("Output = %+v, want NO aep_receipt when the guard refuses to sign", result.Output)
	}
	if loggedCalls != 1 {
		t.Errorf("aepLogf called %d times, want exactly 1 (the refusal logged, non-fatally)", loggedCalls)
	}
}

// --- Tool calling (citadel-cli#603, aceteam #6555) ---------------------------

// TestLLMInferenceHandler_ToolsRequestByteIdenticalWithoutTools pins the
// "no tools key ⇒ identical behavior" contract from #603's definition of done:
// a job payload with no tools/tool_choice and plain text messages must not
// gain ANY new key on the outbound engine request -- not even an empty one.
// Asserting key ABSENCE (not just an empty value) is deliberate: it is the
// assertion that fails if a future edit turns `if len(payload.Tools) > 0`
// into an unconditional assignment.
func TestLLMInferenceHandler_ToolsRequestByteIdenticalWithoutTools(t *testing.T) {
	var gotReq map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["bonsai"] = ts.URL

	job := &Job{
		ID:   "job-no-tools",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "m",
			"backend":  "bonsai",
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}

	if _, present := gotReq["tools"]; present {
		t.Errorf("outbound request = %+v, want no \"tools\" key", gotReq)
	}
	if _, present := gotReq["tool_choice"]; present {
		t.Errorf("outbound request = %+v, want no \"tool_choice\" key", gotReq)
	}
	msgs, _ := gotReq["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("outbound messages = %v, want exactly one", msgs)
	}
	msg, _ := msgs[0].(map[string]any)
	for _, key := range []string{"tool_calls", "tool_call_id", "name"} {
		if _, present := msg[key]; present {
			t.Errorf("outbound message = %+v, want no %q key", msg, key)
		}
	}
	if _, present := result.Output["tool_calls"]; present {
		t.Errorf("Output = %+v, want no \"tool_calls\" key", result.Output)
	}
}

// TestLLMInferenceHandler_ToolsForwardedInRequest asserts that tools,
// tool_choice, and a message history carrying assistant tool_calls plus a
// tool-role result (tool_call_id/name) all reach the engine's outbound
// request intact -- the request-build half of #603.
func TestLLMInferenceHandler_ToolsForwardedInRequest(t *testing.T) {
	var gotReq map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"the weather is sunny"},"finish_reason":"stop"}]}`))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["vllm"] = ts.URL

	job := &Job{
		ID:   "job-tools-request",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":   "m",
			"backend": "vllm",
			"tools": []map[string]any{
				{
					"type": "function",
					"function": map[string]any{
						"name":        "get_weather",
						"description": "Get the weather for a city",
						"parameters": map[string]any{
							"type":       "object",
							"properties": map[string]any{"city": map[string]any{"type": "string"}},
						},
					},
				},
			},
			"tool_choice": "auto",
			"messages": []map[string]any{
				{"role": "user", "content": "weather in SF?"},
				{
					"role":    "assistant",
					"content": "",
					"tool_calls": []map[string]any{
						{
							"id":   "c1",
							"type": "function",
							"function": map[string]any{
								"name":      "get_weather",
								"arguments": `{"city": "SF"}`,
							},
						},
					},
				},
				{
					"role":         "tool",
					"content":      `{"temp": 60}`,
					"tool_call_id": "c1",
					"name":         "get_weather",
				},
			},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}

	tools, ok := gotReq["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("outbound tools = %#v, want a single-element array", gotReq["tools"])
	}
	toolFn, _ := tools[0].(map[string]any)["function"].(map[string]any)
	if toolFn["name"] != "get_weather" {
		t.Errorf("outbound tool function name = %v, want get_weather", toolFn["name"])
	}
	if gotReq["tool_choice"] != "auto" {
		t.Errorf("outbound tool_choice = %v, want \"auto\"", gotReq["tool_choice"])
	}

	msgs, _ := gotReq["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("outbound messages = %v, want 3", msgs)
	}
	assistantMsg, _ := msgs[1].(map[string]any)
	assistantToolCalls, ok := assistantMsg["tool_calls"].([]any)
	if !ok || len(assistantToolCalls) != 1 {
		t.Fatalf("assistant message tool_calls = %#v, want single-element array", assistantMsg["tool_calls"])
	}
	tc0, _ := assistantToolCalls[0].(map[string]any)
	if tc0["id"] != "c1" {
		t.Errorf("assistant tool_calls[0].id = %v, want c1", tc0["id"])
	}

	toolResultMsg, _ := msgs[2].(map[string]any)
	if toolResultMsg["tool_call_id"] != "c1" {
		t.Errorf("tool-role message tool_call_id = %v, want c1", toolResultMsg["tool_call_id"])
	}
	if toolResultMsg["name"] != "get_weather" {
		t.Errorf("tool-role message name = %v, want get_weather", toolResultMsg["name"])
	}
}

// TestLLMInferenceHandler_ToolsRequestByteIdenticalWithExplicitNullTools is
// the citadel-cli#933 regression test: a payload carrying a LITERAL
// `"tools": null` (as opposed to no "tools" key at all, which
// TestLLMInferenceHandler_ToolsRequestByteIdenticalWithoutTools already
// covers) must still omit the "tools"/"tool_choice" keys from the outbound
// engine request. Before #933's fix, executeChatCompletionsAt gated on a bare
// len(payload.Tools) > 0 -- json.RawMessage("null") is 4 bytes, so it passed
// that check and forwarded a literal `"tools": null` to the engine.
func TestLLMInferenceHandler_ToolsRequestByteIdenticalWithExplicitNullTools(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools any
	}{
		{name: "explicit null", tools: nil},
		{name: "empty array", tools: []any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotReq map[string]any
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				_ = json.NewDecoder(r.Body).Decode(&gotReq)
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
			}))
			defer ts.Close()

			h := NewLLMInferenceHandler()
			h.baseURLs["bonsai"] = ts.URL

			job := &Job{
				ID:   "job-null-tools",
				Type: JobTypeLLMInference,
				Payload: map[string]any{
					"model":       "m",
					"backend":     "bonsai",
					"messages":    []map[string]any{{"role": "user", "content": "hi"}},
					"tools":       tc.tools,
					"tool_choice": nil,
				},
			}
			result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, want success", result)
			}

			if v, present := gotReq["tools"]; present {
				t.Errorf("outbound request tools = %#v (present=%v), want no \"tools\" key", v, present)
			}
			if v, present := gotReq["tool_choice"]; present {
				t.Errorf("outbound request tool_choice = %#v (present=%v), want no \"tool_choice\" key", v, present)
			}
		})
	}
}

// TestLLMInferenceHandler_ChatCompletionsFormatAndThinkByteIdenticalWithout is
// the S4b (aceteam-ai/aceteam#9817) analogue of the ollama S2 byte-identical
// test, for the shared OpenAI-compat chat path (executeChatCompletionsAt,
// vllm/llamacpp/bonsai/unlimited-ocr): a request that sets neither
// response_format nor think must gain NO "response_format" and NO
// "chat_template_kwargs" key on the outbound /v1/chat/completions body. The
// "explicit null" subcase carries a LITERAL `"response_format": null` (which
// parseLLMInferencePayload lands as the 4-byte `null` json.RawMessage), so it
// is the assertion that fails if a future edit swaps hasJSONValue for a bare
// len() check (citadel-cli#933).
func TestLLMInferenceHandler_ChatCompletionsFormatAndThinkByteIdenticalWithout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload map[string]any
	}{
		{
			name: "no fields",
			payload: map[string]any{
				"model":    "m",
				"backend":  "vllm",
				"messages": []map[string]any{{"role": "user", "content": "hi"}},
			},
		},
		{
			name: "explicit null response_format",
			payload: map[string]any{
				"model":           "m",
				"backend":         "vllm",
				"messages":        []map[string]any{{"role": "user", "content": "hi"}},
				"response_format": nil,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotReq map[string]any
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				_ = json.NewDecoder(r.Body).Decode(&gotReq)
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
			}))
			defer ts.Close()

			h := NewLLMInferenceHandler()
			h.baseURLs["vllm"] = ts.URL

			job := &Job{
				ID:      "job-vllm-no-format-think",
				Type:    JobTypeLLMInference,
				Payload: tc.payload,
			}
			result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, want success", result)
			}
			if _, present := gotReq["response_format"]; present {
				t.Errorf("outbound request = %+v, want no \"response_format\" key", gotReq)
			}
			if _, present := gotReq["chat_template_kwargs"]; present {
				t.Errorf("outbound request = %+v, want no \"chat_template_kwargs\" key", gotReq)
			}
		})
	}
}

// TestLLMInferenceHandler_ChatCompletionsResponseFormatForwardedVerbatim
// asserts that an OpenAI-shaped response_format reaches vLLM's outbound
// /v1/chat/completions body VERBATIM -- the full wrapper (type: json_schema
// AND the json_schema object) intact, NOT reshaped to ollama's inner-schema
// `format` and NOT rewritten to vLLM's older `guided_json`. The json_schema
// wrapper-present assertion is the deliberate inverse of the ollama test's
// "no json_schema key" assertion, pinning that the ollama translation was not
// copied onto this path.
func TestLLMInferenceHandler_ChatCompletionsResponseFormatForwardedVerbatim(t *testing.T) {
	var gotReq map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"years_of_experience\":0}"},"finish_reason":"stop"}]}`))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["vllm"] = ts.URL

	job := &Job{
		ID:   "job-vllm-response-format-verbatim",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":   "m",
			"backend": "vllm",
			"response_format": map[string]any{
				"type": "json_schema",
				"json_schema": map[string]any{
					"name": "resume",
					"schema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"years_of_experience": map[string]any{"type": "number"},
						},
						"required": []any{"years_of_experience"},
					},
					"strict": true,
				},
			},
			"messages": []map[string]any{{"role": "user", "content": "extract"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	rf, ok := gotReq["response_format"].(map[string]any)
	if !ok {
		t.Fatalf("outbound response_format = %#v (%T), want the OpenAI response_format object", gotReq["response_format"], gotReq["response_format"])
	}
	if rf["type"] != "json_schema" {
		t.Errorf("response_format.type = %v, want json_schema (verbatim)", rf["type"])
	}
	// The full OpenAI wrapper must survive -- the inverse of the ollama path,
	// which strips down to json_schema.schema.
	js, ok := rf["json_schema"].(map[string]any)
	if !ok {
		t.Fatalf("response_format.json_schema = %#v, want the wrapper object present (verbatim, not reshaped to the inner schema)", rf["json_schema"])
	}
	if js["name"] != "resume" {
		t.Errorf("response_format.json_schema.name = %v, want resume", js["name"])
	}
	// vLLM's OWN older shorthand must never be synthesized here.
	if _, present := gotReq["guided_json"]; present {
		t.Errorf("outbound request = %+v, want no \"guided_json\" key (response_format is forwarded verbatim, not translated)", gotReq)
	}
	// The ollama-shaped `format` key must never appear on the OpenAI path.
	if _, present := gotReq["format"]; present {
		t.Errorf("outbound request = %+v, want no \"format\" key (that is the ollama translation)", gotReq)
	}
}

// TestLLMInferenceHandler_ChatCompletionsThinkForwarded asserts the tri-state
// think toggle on the vLLM/OpenAI-compat path: a payload think:true or
// think:false both set chat_template_kwargs.enable_thinking to that bool
// (false must still forward -- a deterministic call relies on it to suppress a
// reasoning model's <think> block). The no-top-level-"think"-key assertion pins
// that the ollama block's `reqPayload["think"]` line was not copy-pasted here.
func TestLLMInferenceHandler_ChatCompletionsThinkForwarded(t *testing.T) {
	for _, want := range []bool{true, false} {
		want := want
		t.Run(fmt.Sprintf("think=%v", want), func(t *testing.T) {
			var gotReq map[string]any
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				_ = json.NewDecoder(r.Body).Decode(&gotReq)
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
			}))
			defer ts.Close()

			h := NewLLMInferenceHandler()
			h.baseURLs["vllm"] = ts.URL

			job := &Job{
				ID:   "job-vllm-think",
				Type: JobTypeLLMInference,
				Payload: map[string]any{
					"model":    "m",
					"backend":  "vllm",
					"think":    want,
					"messages": []map[string]any{{"role": "user", "content": "hi"}},
				},
			}
			result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, want success", result)
			}
			ctk, ok := gotReq["chat_template_kwargs"].(map[string]any)
			if !ok {
				t.Fatalf("outbound chat_template_kwargs = %#v (%T), want a map (tri-state: false must still forward)", gotReq["chat_template_kwargs"], gotReq["chat_template_kwargs"])
			}
			et, present := ctk["enable_thinking"]
			if !present {
				t.Fatalf("chat_template_kwargs = %+v, want an \"enable_thinking\" key", ctk)
			}
			if gotBool, _ := et.(bool); gotBool != want {
				t.Errorf("chat_template_kwargs.enable_thinking = %v, want %v", et, want)
			}
			// vLLM uses chat_template_kwargs.enable_thinking, NOT ollama's
			// top-level `think` boolean.
			if _, present := gotReq["think"]; present {
				t.Errorf("outbound request = %+v, want no top-level \"think\" key (that is the ollama shape)", gotReq)
			}
		})
	}
}

// TestLLMInferenceHandler_BufferedToolCallsResponse asserts that a buffered
// (non-streaming) engine response carrying message.tool_calls surfaces them
// on JobResult.Output, with finish_reason forwarded as "tool_calls" and no
// spurious empty-content chunk published (a tool_calls-only reply has no text
// worth publishing as a chunk).
func TestLLMInferenceHandler_BufferedToolCallsResponse(t *testing.T) {
	body := `{"choices":[{"message":{"content":"","tool_calls":[` +
		`{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"SF\"}"}}` +
		`]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["bonsai"] = ts.URL

	job := &Job{
		ID:   "job-buffered-tool-calls",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":   "m",
			"backend": "bonsai",
			"tools": []map[string]any{
				{"type": "function", "function": map[string]any{"name": "get_weather"}},
			},
			"messages": []map[string]any{{"role": "user", "content": "weather in SF?"}},
		},
	}
	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), job, stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := result.Output["finish_reason"].(string); got != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", got)
	}
	if got, _ := result.Output["content"].(string); got != "" {
		t.Errorf("content = %q, want empty (tool_calls-only reply)", got)
	}
	raw, ok := result.Output["tool_calls"].(json.RawMessage)
	if !ok {
		t.Fatalf("Output[\"tool_calls\"] = %#v (%T), want json.RawMessage", result.Output["tool_calls"], result.Output["tool_calls"])
	}
	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("tool_calls did not unmarshal as an array: %v", err)
	}
	if len(parsed) != 1 || parsed[0]["id"] != "call_1" {
		t.Errorf("tool_calls = %v, want one entry with id call_1", parsed)
	}
	fn, _ := parsed[0]["function"].(map[string]any)
	if fn["name"] != "get_weather" {
		t.Errorf("tool_calls[0].function.name = %v, want get_weather", fn["name"])
	}
	if len(stream.chunks) != 0 {
		t.Errorf("chunks = %v, want none published for a tool_calls-only reply", stream.chunks)
	}
}

// TestLLMInferenceHandler_StreamingToolCallsAccumulate drives a tool-calling
// SSE stream where the tool_calls delta arrives split across multiple frames
// (id+name on the first, arguments fragments on the next two -- the real
// OpenAI streaming shape) and asserts the merged, final tool_calls array is
// returned on JobResult.Output with finish_reason "tool_calls". Per this
// file's streamChatCompletions doc comment, no per-chunk tool_calls delta is
// asserted here -- only the terminal result, which is what the real consumer
// (aceteam's FabricInferenceClient._event_to_chunk "end" branch) reads.
func TestLLMInferenceHandler_StreamingToolCallsAccumulate(t *testing.T) {
	frames := []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"SF\"}"}}]}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
	}
	ts := newChatCompletionsServer(t, frames, nil)
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["bonsai"] = ts.URL

	job := &Job{
		ID:   "job-streaming-tool-calls",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":   "bonsai-27b",
			"backend": "bonsai",
			"stream":  true,
			"tools": []map[string]any{
				{"type": "function", "function": map[string]any{"name": "get_weather"}},
			},
			"messages": []map[string]any{{"role": "user", "content": "weather in SF?"}},
		},
	}
	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), job, stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := result.Output["finish_reason"].(string); got != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", got)
	}
	if got, _ := result.Output["content"].(string); got != "" {
		t.Errorf("content = %q, want empty", got)
	}
	if len(stream.chunks) != 0 {
		t.Errorf("chunks = %v, want none (no delta.content in any frame)", stream.chunks)
	}
	raw, ok := result.Output["tool_calls"].(json.RawMessage)
	if !ok {
		t.Fatalf("Output[\"tool_calls\"] = %#v (%T), want json.RawMessage", result.Output["tool_calls"], result.Output["tool_calls"])
	}
	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("tool_calls did not unmarshal as an array: %v", err)
	}
	if len(parsed) != 1 {
		t.Fatalf("tool_calls = %v, want exactly one merged entry", parsed)
	}
	if parsed[0]["id"] != "call_1" {
		t.Errorf("tool_calls[0].id = %v, want call_1", parsed[0]["id"])
	}
	fn, _ := parsed[0]["function"].(map[string]any)
	if fn["name"] != "get_weather" {
		t.Errorf("tool_calls[0].function.name = %v, want get_weather", fn["name"])
	}
	if fn["arguments"] != `{"city":"SF"}` {
		t.Errorf("tool_calls[0].function.arguments = %v, want merged JSON string", fn["arguments"])
	}
}

// TestLLMInferenceHandler_StreamingTextUnaffectedByToolCallPlumbing is the
// #603 "no tools key ⇒ identical behavior" pin for the streaming path: a
// plain text stream (no tool_calls deltas anywhere) must still report
// finish_reason "stop" exactly as TestLLMInferenceHandler_ChatStreaming
// already asserts, and gain no "tool_calls" key.
func TestLLMInferenceHandler_StreamingTextUnaffectedByToolCallPlumbing(t *testing.T) {
	frames := []string{
		`data: {"choices":[{"delta":{"content":"Hello"}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"length"}]}`,
		`data: [DONE]`,
	}
	ts := newChatCompletionsServer(t, frames, nil)
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["bonsai"] = ts.URL

	job := &Job{
		ID:   "job-streaming-text-only",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "bonsai-27b",
			"backend":  "bonsai",
			"stream":   true,
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		},
	}
	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), job, stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	// finish_reason stays "stop" even though the upstream sent "length" --
	// this streaming path has never forwarded a real finish_reason other than
	// "tool_calls" (see streamChatCompletions's gate), so a text-only stream's
	// output is unchanged by #603.
	if got, _ := result.Output["finish_reason"].(string); got != "stop" {
		t.Errorf("finish_reason = %q, want stop (unchanged pre-#603 behavior)", got)
	}
	if _, present := result.Output["tool_calls"]; present {
		t.Errorf("Output = %+v, want no \"tool_calls\" key", result.Output)
	}
}

// TestLLMInferenceHandler_GroundingGuardrailHandlesToolCallsOnlyResponse pins
// the #603 grounding-guardrail interaction explicitly asked for: a
// tool_calls-only response (empty content) must not crash the guardrail or
// false-flag anything -- it is vacuously grounded because there is no text to
// check (internal/trust.CheckGrounding's ClaimsChecked==0 case).
func TestLLMInferenceHandler_GroundingGuardrailHandlesToolCallsOnlyResponse(t *testing.T) {
	t.Setenv(groundingGuardrailEnvVar, "1")

	body := `{"choices":[{"message":{"content":"","tool_calls":[` +
		`{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}` +
		`]},"finish_reason":"tool_calls"}]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["bonsai"] = ts.URL

	job := &Job{
		ID:   "job-grounding-tool-calls",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "m",
			"backend":  "bonsai",
			"messages": []map[string]any{{"role": "user", "content": "weather in SF?"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	grounding, ok := result.Output["grounding"].(map[string]any)
	if !ok {
		t.Fatalf("Output[\"grounding\"] = %#v, want map[string]any", result.Output["grounding"])
	}
	if grounded, _ := grounding["grounded"].(bool); !grounded {
		t.Errorf("grounding[\"grounded\"] = %v, want true (nothing to check)", grounded)
	}
	if checked, _ := grounding["claims_checked"].(int); checked != 0 {
		t.Errorf("grounding[\"claims_checked\"] = %v, want 0", grounding["claims_checked"])
	}
	if _, present := result.Output["tool_calls"]; !present {
		t.Errorf("Output = %+v, want tool_calls to still be present alongside grounding", result.Output)
	}
}

// TestLLMInferenceHandler_BufferedReasoningFallbackSkippedWhenToolCallsPresent
// pins the advisor-caught collision between the thinking-model reasoning_content
// fallback and tool_calls: a response with empty content, non-empty
// reasoning_content, AND tool_calls must NOT promote the chain-of-thought to
// `content` -- doing so would render the CoT as a bogus visible assistant
// reply alongside the tool call.
func TestLLMInferenceHandler_BufferedReasoningFallbackSkippedWhenToolCallsPresent(t *testing.T) {
	body := `{"choices":[{"message":{"content":"","reasoning_content":"I should check the weather API",` +
		`"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},` +
		`"finish_reason":"tool_calls"}]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["bonsai"] = ts.URL

	job := &Job{
		ID:   "job-reasoning-vs-tool-calls",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "m",
			"backend":  "bonsai",
			"messages": []map[string]any{{"role": "user", "content": "weather in SF?"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := result.Output["content"].(string); got != "" {
		t.Errorf("content = %q, want empty (reasoning must not leak into content when tool_calls present)", got)
	}
	if _, present := result.Output["tool_calls"]; !present {
		t.Errorf("Output = %+v, want tool_calls present", result.Output)
	}
}

// TestLLMInferenceHandler_BufferedContentAndToolCallsBothPresent covers the
// OpenAI-permitted "narration + tool call" shape (e.g. "Let me check the
// weather" alongside a tool_calls array) — real, non-empty `content` must be
// preserved verbatim (NOT zeroed out just because tool_calls are also
// present) and still publish its parity chunk, while `tool_calls` also
// attaches. This is the case advisor review flagged as needing an explicit
// pin: a future "simplify the branch to `if len(msg.ToolCalls) > 0 { content
// = "" }`" edit would pass every other tool_calls test but fail this one.
func TestLLMInferenceHandler_BufferedContentAndToolCallsBothPresent(t *testing.T) {
	body := `{"choices":[{"message":{"content":"Let me check the weather.",` +
		`"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},` +
		`"finish_reason":"tool_calls"}]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["bonsai"] = ts.URL

	job := &Job{
		ID:   "job-content-and-tool-calls",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "m",
			"backend":  "bonsai",
			"messages": []map[string]any{{"role": "user", "content": "weather in SF?"}},
		},
	}
	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), job, stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := result.Output["content"].(string); got != "Let me check the weather." {
		t.Errorf("content = %q, want the narration text preserved", got)
	}
	if _, present := result.Output["tool_calls"]; !present {
		t.Errorf("Output = %+v, want tool_calls present alongside content", result.Output)
	}
	if len(stream.chunks) != 1 || stream.chunks[0] != "Let me check the weather." {
		t.Errorf("chunks = %v, want the narration published as a single parity chunk", stream.chunks)
	}
}

// TestLLMInferenceHandler_ToolCallsNullOrEmptyTreatedAsAbsent is the coordinator
// review pin for a real robustness gap: json.RawMessage's byte length alone is
// NOT a meaningful "tool calls present" check -- the literal JSON `null` is 4
// bytes and `[]` is 2 bytes, both len(raw) > 0 despite meaning "no tool calls".
// A Pydantic-typed engine response can plausibly serialize an explicit
// "tool_calls": null (or []) on an ORDINARY reply. Before the hasToolCalls fix,
// a thinking model (e.g. bonsai) with empty content, non-empty
// reasoning_content, AND an explicit null/empty tool_calls field would take the
// "tool_calls present" branch and NOT fall back to reasoning_content -- the
// caller got an empty reply instead of the reasoning. This must FAIL against
// the old `len(msg.ToolCalls) > 0` check.
func TestLLMInferenceHandler_ToolCallsNullOrEmptyTreatedAsAbsent(t *testing.T) {
	cases := []struct {
		name         string
		toolCallsRaw string
	}{
		{name: "explicit null", toolCallsRaw: `null`},
		{name: "empty array", toolCallsRaw: `[]`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"choices":[{"message":{"content":"","reasoning_content":"thinking hard about the weather",` +
				`"tool_calls":` + tc.toolCallsRaw + `},"finish_reason":"stop"}]}`
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				_, _ = w.Write([]byte(body))
			}))
			defer ts.Close()

			h := NewLLMInferenceHandler()
			h.baseURLs["bonsai"] = ts.URL

			job := &Job{
				ID:   "job-null-tool-calls-" + tc.name,
				Type: JobTypeLLMInference,
				Payload: map[string]any{
					"model":    "m",
					"backend":  "bonsai",
					"messages": []map[string]any{{"role": "user", "content": "weather in SF?"}},
				},
			}
			stream := &MockStreamWriter{}
			result, err := h.Execute(context.Background(), job, stream)
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, want success", result)
			}
			if got, _ := result.Output["content"].(string); got != "" {
				t.Errorf("content = %q, want no reasoning in answer", got)
			}
			if got := result.Output["reasoning_content"]; got != "thinking hard about the weather" {
				t.Errorf("reasoning_content = %v, want the separate reasoning", got)
			}
			if _, present := result.Output["tool_calls"]; present {
				t.Errorf("Output = %+v, want no \"tool_calls\" key (tool_calls=%s means absent)", result.Output, tc.toolCallsRaw)
			}
			if len(stream.chunks) > 0 && strings.Join(stream.chunks, "") != "" {
				t.Errorf("answer chunks = %v, want no reasoning", stream.chunks)
			}
		})
	}
}

// TestLLMInferenceHandler_RequestSideNullToolCallsNotForwarded is the
// request-build analogue of the response-side fix above: an assistant
// message in the incoming payload carrying an explicit "tool_calls": null (or
// []) must not gain a spurious "tool_calls" key on the outbound engine
// request -- it must behave exactly like an absent field.
func TestLLMInferenceHandler_RequestSideNullToolCallsNotForwarded(t *testing.T) {
	cases := []struct {
		name          string
		toolCallsJSON json.RawMessage
	}{
		{name: "explicit null", toolCallsJSON: json.RawMessage(`null`)},
		{name: "empty array", toolCallsJSON: json.RawMessage(`[]`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotReq map[string]any
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				_ = json.NewDecoder(r.Body).Decode(&gotReq)
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`))
			}))
			defer ts.Close()

			h := NewLLMInferenceHandler()
			h.baseURLs["bonsai"] = ts.URL

			// Build the payload directly (not via a job.Payload map[string]any
			// round-trip) so the ChatMessage.ToolCalls field is exactly the raw
			// literal under test, matching how parseLLMInferencePayload would
			// decode an engine/backend that actually sent this literal.
			payload := &jobs.LLMInferencePayload{
				Model:   "m",
				Backend: "bonsai",
				Messages: []jobs.ChatMessage{
					{Role: "user", Content: json.RawMessage(`"hi"`)},
					{Role: "assistant", Content: json.RawMessage(`"ok"`), ToolCalls: tc.toolCallsJSON},
				},
			}
			result, err := h.executeLlamaCppAt(context.Background(), &MockStreamWriter{}, payload, ts.URL, "job-null-tool-calls-req-"+tc.name)
			if err != nil {
				t.Fatalf("executeLlamaCppAt error: %v", err)
			}
			if result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, want success", result)
			}

			msgs, _ := gotReq["messages"].([]any)
			if len(msgs) != 2 {
				t.Fatalf("outbound messages = %v, want 2", msgs)
			}
			assistantMsg, _ := msgs[1].(map[string]any)
			if _, present := assistantMsg["tool_calls"]; present {
				t.Errorf("outbound assistant message = %+v, want no \"tool_calls\" key (input was %s)", assistantMsg, tc.toolCallsJSON)
			}
		})
	}
}

// TestLLMInferenceHandler_OllamaToolsRequestByteIdenticalWithoutTools mirrors
// TestLLMInferenceHandler_ToolsRequestByteIdenticalWithoutTools for the
// native Ollama /api/chat path (citadel-cli#603's ollama half): a text-only
// request's outbound body must gain no "tools" key, and a text-only
// response's Output must gain no "tool_calls" key.
func TestLLMInferenceHandler_OllamaToolsRequestByteIdenticalWithoutTools(t *testing.T) {
	var gotReq map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"ok"},"done":true}`))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL

	job := &Job{
		ID:   "job-ollama-no-tools",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "m",
			"backend":  "ollama",
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}

	if _, present := gotReq["tools"]; present {
		t.Errorf("outbound request = %+v, want no \"tools\" key", gotReq)
	}
	if _, present := result.Output["tool_calls"]; present {
		t.Errorf("Output = %+v, want no \"tool_calls\" key", result.Output)
	}
	if got, _ := result.Output["finish_reason"].(string); got != "stop" {
		t.Errorf("finish_reason = %q, want stop", got)
	}
}

// TestLLMInferenceHandler_OllamaToolsForwardedInRequest asserts that tools
// reach the outbound Ollama request when the payload carries them, and that
// a prior assistant turn's tool_calls (OpenAI shape, as stored on
// ChatMessage) is converted to Ollama's native request shape --
// function.arguments as a JSON OBJECT, and no id/type field -- per
// openAIToolCallsToOllama's doc comment.
func TestLLMInferenceHandler_OllamaToolsForwardedInRequest(t *testing.T) {
	var gotReq map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"sunny"},"done":true}`))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL

	job := &Job{
		ID:   "job-ollama-tools-request",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":   "m",
			"backend": "ollama",
			"tools": []map[string]any{
				{
					"type": "function",
					"function": map[string]any{
						"name":        "get_weather",
						"description": "Get the weather for a city",
						"parameters": map[string]any{
							"type":       "object",
							"properties": map[string]any{"city": map[string]any{"type": "string"}},
						},
					},
				},
			},
			"messages": []map[string]any{
				{"role": "user", "content": "weather in SF?"},
				{
					"role":    "assistant",
					"content": "",
					"tool_calls": []map[string]any{
						{
							"id":   "c1",
							"type": "function",
							"function": map[string]any{
								"name":      "get_weather",
								"arguments": `{"city": "SF"}`,
							},
						},
					},
				},
				{
					"role":         "tool",
					"content":      `{"temp": 60}`,
					"tool_call_id": "c1",
					"name":         "get_weather",
				},
			},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}

	tools, ok := gotReq["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("outbound tools = %#v, want a single-element array", gotReq["tools"])
	}

	msgs, _ := gotReq["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("outbound messages = %v, want 3", msgs)
	}
	assistantMsg, _ := msgs[1].(map[string]any)
	assistantToolCalls, ok := assistantMsg["tool_calls"].([]any)
	if !ok || len(assistantToolCalls) != 1 {
		t.Fatalf("assistant message tool_calls = %#v, want single-element array", assistantMsg["tool_calls"])
	}
	tc0, _ := assistantToolCalls[0].(map[string]any)
	if _, present := tc0["id"]; present {
		t.Errorf("ollama-shaped tool_calls[0] = %+v, want no \"id\" key (Ollama assigns none)", tc0)
	}
	fn0, _ := tc0["function"].(map[string]any)
	if fn0["name"] != "get_weather" {
		t.Errorf("tool_calls[0].function.name = %v, want get_weather", fn0["name"])
	}
	args, ok := fn0["arguments"].(map[string]any)
	if !ok {
		t.Fatalf("tool_calls[0].function.arguments = %#v (%T), want a JSON object (Ollama's request shape), not a string", fn0["arguments"], fn0["arguments"])
	}
	if args["city"] != "SF" {
		t.Errorf("tool_calls[0].function.arguments.city = %v, want SF", args["city"])
	}

	toolResultMsg, _ := msgs[2].(map[string]any)
	if toolResultMsg["name"] != "get_weather" {
		t.Errorf("tool-role message name = %v, want get_weather", toolResultMsg["name"])
	}
}

// TestLLMInferenceHandler_OllamaBufferedToolCallsResponse asserts a buffered
// Ollama /api/chat response carrying message.tool_calls (Ollama's native
// shape: function.arguments as a JSON OBJECT, no id) is converted to the
// OpenAI shape (id, type: "function", function.arguments as a JSON STRING)
// on JobResult.Output, with finish_reason "tool_calls" and no spurious
// empty-content chunk published.
func TestLLMInferenceHandler_OllamaBufferedToolCallsResponse(t *testing.T) {
	body := `{"message":{"role":"assistant","content":"",` +
		`"tool_calls":[{"function":{"name":"get_weather","arguments":{"city":"SF"}}}]},` +
		`"done":true,"prompt_eval_count":10,"eval_count":5}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL

	job := &Job{
		ID:   "job-ollama-buffered-tool-calls",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":   "m",
			"backend": "ollama",
			"tools": []map[string]any{
				{"type": "function", "function": map[string]any{"name": "get_weather"}},
			},
			"messages": []map[string]any{{"role": "user", "content": "weather in SF?"}},
		},
	}
	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), job, stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := result.Output["finish_reason"].(string); got != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", got)
	}
	if got, _ := result.Output["content"].(string); got != "" {
		t.Errorf("content = %q, want empty (tool_calls-only reply)", got)
	}
	raw, ok := result.Output["tool_calls"].(json.RawMessage)
	if !ok {
		t.Fatalf("Output[\"tool_calls\"] = %#v (%T), want json.RawMessage", result.Output["tool_calls"], result.Output["tool_calls"])
	}
	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("tool_calls did not unmarshal as an array: %v", err)
	}
	if len(parsed) != 1 {
		t.Fatalf("tool_calls = %v, want one entry", parsed)
	}
	if id, _ := parsed[0]["id"].(string); id == "" {
		t.Errorf("tool_calls[0].id = %v, want a non-empty synthetic id (Ollama assigns none)", parsed[0]["id"])
	}
	if parsed[0]["type"] != "function" {
		t.Errorf("tool_calls[0].type = %v, want function", parsed[0]["type"])
	}
	fn, _ := parsed[0]["function"].(map[string]any)
	if fn["name"] != "get_weather" {
		t.Errorf("tool_calls[0].function.name = %v, want get_weather", fn["name"])
	}
	argsStr, ok := fn["arguments"].(string)
	if !ok {
		t.Fatalf("tool_calls[0].function.arguments = %#v (%T), want a JSON string (OpenAI shape, converted from Ollama's object)", fn["arguments"], fn["arguments"])
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(argsStr), &args); err != nil {
		t.Fatalf("tool_calls[0].function.arguments %q did not parse as JSON: %v", argsStr, err)
	}
	if args["city"] != "SF" {
		t.Errorf("tool_calls[0].function.arguments.city = %v, want SF", args["city"])
	}
	if len(stream.chunks) != 0 {
		t.Errorf("chunks = %v, want none published for a tool_calls-only reply", stream.chunks)
	}
}

// TestLLMInferenceHandler_OllamaStreamingToolCallsResponse drives an Ollama
// streaming (NDJSON) response where the tool call arrives complete in a
// single frame -- Ollama's protocol has no per-token tool_calls delta the way
// OpenAI's streaming shape does -- and asserts the converted, OpenAI-shaped
// tool_calls array is still returned on the terminal JobResult.Output with
// finish_reason "tool_calls", matching the buffered path's contract.
func TestLLMInferenceHandler_OllamaStreamingToolCallsResponse(t *testing.T) {
	frames := []string{
		`{"message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"get_weather","arguments":{"city":"SF"}}}]},"done":false}`,
		`{"message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":9,"eval_count":4}`,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f + "\n"))
		}
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL

	job := &Job{
		ID:   "job-ollama-streaming-tool-calls",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":   "m",
			"backend": "ollama",
			"stream":  true,
			"tools": []map[string]any{
				{"type": "function", "function": map[string]any{"name": "get_weather"}},
			},
			"messages": []map[string]any{{"role": "user", "content": "weather in SF?"}},
		},
	}
	stream := &MockStreamWriter{}
	result, err := h.Execute(context.Background(), job, stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := result.Output["finish_reason"].(string); got != "tool_calls" {
		t.Errorf("finish_reason = %q, want tool_calls", got)
	}
	if len(stream.chunks) != 0 {
		t.Errorf("chunks = %v, want none (no content in any frame)", stream.chunks)
	}
	raw, ok := result.Output["tool_calls"].(json.RawMessage)
	if !ok {
		t.Fatalf("Output[\"tool_calls\"] = %#v (%T), want json.RawMessage", result.Output["tool_calls"], result.Output["tool_calls"])
	}
	var parsed []map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("tool_calls did not unmarshal: %v", err)
	}
	if len(parsed) != 1 {
		t.Fatalf("tool_calls = %v, want one entry", parsed)
	}
	fn, _ := parsed[0]["function"].(map[string]any)
	if fn["name"] != "get_weather" {
		t.Errorf("tool_calls[0].function.name = %v, want get_weather", fn["name"])
	}
}

// --- Structured output `format` + `think` toggle (aceteam-ai/aceteam#9817 S2) ---

// TestLLMInferenceHandler_OllamaFormatAndThinkByteIdenticalWithout mirrors
// TestLLMInferenceHandler_OllamaToolsRequestByteIdenticalWithoutTools for the
// two S2 fields: a request that sets neither response_format nor think must
// gain no "format" and no "think" key on the outbound /api/chat body, so an
// old-shaped request is byte-identical to the pre-S2 behavior.
func TestLLMInferenceHandler_OllamaFormatAndThinkByteIdenticalWithout(t *testing.T) {
	var gotReq map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"ok"},"done":true}`))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL

	job := &Job{
		ID:   "job-ollama-no-format-think",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "m",
			"backend":  "ollama",
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if _, present := gotReq["format"]; present {
		t.Errorf("outbound request = %+v, want no \"format\" key", gotReq)
	}
	if _, present := gotReq["think"]; present {
		t.Errorf("outbound request = %+v, want no \"think\" key", gotReq)
	}
}

// TestLLMInferenceHandler_OllamaResponseFormatJSONSchemaForwarded asserts an
// OpenAI-shaped response_format of type json_schema is translated to ollama's
// `format` as the INNER json_schema.schema object (not the OpenAI wrapper),
// forwarded verbatim.
func TestLLMInferenceHandler_OllamaResponseFormatJSONSchemaForwarded(t *testing.T) {
	var gotReq map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"{\"years_of_experience\":0}"},"done":true}`))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL

	job := &Job{
		ID:   "job-ollama-response-format-schema",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":   "m",
			"backend": "ollama",
			"response_format": map[string]any{
				"type": "json_schema",
				"json_schema": map[string]any{
					"name": "resume",
					"schema": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"years_of_experience": map[string]any{"type": "number"},
						},
						"required": []any{"years_of_experience"},
					},
					"strict": true,
				},
			},
			"messages": []map[string]any{{"role": "user", "content": "extract"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	format, ok := gotReq["format"].(map[string]any)
	if !ok {
		t.Fatalf("outbound format = %#v (%T), want the inner JSON Schema object", gotReq["format"], gotReq["format"])
	}
	// It must be the inner schema, NOT the OpenAI response_format wrapper.
	if _, present := format["json_schema"]; present {
		t.Errorf("format = %+v, want the inner schema, not the OpenAI wrapper (has json_schema key)", format)
	}
	if format["type"] != "object" {
		t.Errorf("format.type = %v, want object (the schema's own type)", format["type"])
	}
	props, _ := format["properties"].(map[string]any)
	yoe, _ := props["years_of_experience"].(map[string]any)
	if yoe["type"] != "number" {
		t.Errorf("format.properties.years_of_experience.type = %v, want number", yoe["type"])
	}
}

// TestLLMInferenceHandler_OllamaResponseFormatJSONObjectForwarded asserts an
// OpenAI-shaped response_format of type json_object is translated to ollama's
// `format: "json"` structured-output shorthand.
func TestLLMInferenceHandler_OllamaResponseFormatJSONObjectForwarded(t *testing.T) {
	var gotReq map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"{}"},"done":true}`))
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL

	job := &Job{
		ID:   "job-ollama-response-format-object",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":           "m",
			"backend":         "ollama",
			"response_format": map[string]any{"type": "json_object"},
			"messages":        []map[string]any{{"role": "user", "content": "json please"}},
		},
	}
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := gotReq["format"].(string); got != "json" {
		t.Errorf("outbound format = %#v, want the string \"json\"", gotReq["format"])
	}
}

// TestLLMInferenceHandler_OllamaThinkForwarded asserts the tri-state think
// toggle: a payload think:true forwards think:true, and (critically) a payload
// think:false forwards think:false rather than omitting it -- ollama accepts
// think:false on a non-thinking model, and a structured/deterministic call
// relies on it to suppress reasoning.
func TestLLMInferenceHandler_OllamaThinkForwarded(t *testing.T) {
	for _, want := range []bool{true, false} {
		want := want
		t.Run(fmt.Sprintf("think=%v", want), func(t *testing.T) {
			var gotReq map[string]any
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				_ = json.NewDecoder(r.Body).Decode(&gotReq)
				_, _ = w.Write([]byte(`{"message":{"role":"assistant","content":"ok"},"done":true}`))
			}))
			defer ts.Close()

			h := NewLLMInferenceHandler()
			h.baseURLs["ollama"] = ts.URL

			job := &Job{
				ID:   "job-ollama-think",
				Type: JobTypeLLMInference,
				Payload: map[string]any{
					"model":    "m",
					"backend":  "ollama",
					"think":    want,
					"messages": []map[string]any{{"role": "user", "content": "hi"}},
				},
			}
			result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, want success", result)
			}
			got, present := gotReq["think"]
			if !present {
				t.Fatalf("outbound request = %+v, want a \"think\" key (tri-state: false must still forward)", gotReq)
			}
			if gotBool, _ := got.(bool); gotBool != want {
				t.Errorf("outbound think = %v, want %v", got, want)
			}
		})
	}
}

// Ollama's thinking channel stays separate even when no answer was produced.
func TestLLMInferenceHandler_OllamaBufferedThinkingFallback(t *testing.T) {
	t.Run("empty content falls back to thinking", func(t *testing.T) {
		body := `{"message":{"role":"assistant","content":"","thinking":"the reasoning"},` +
			`"done":true,"prompt_eval_count":10,"eval_count":5}`
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveReadinessProbe(w, r) {
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()

		h := NewLLMInferenceHandler()
		h.baseURLs["ollama"] = ts.URL

		stream := &MockStreamWriter{}
		job := &Job{
			ID:   "job-ollama-thinking-fallback",
			Type: JobTypeLLMInference,
			Payload: map[string]any{
				"model":    "m",
				"backend":  "ollama",
				"messages": []map[string]any{{"role": "user", "content": "hi"}},
			},
		}
		result, err := h.Execute(context.Background(), job, stream)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if result == nil || result.Status != JobStatusSuccess {
			t.Fatalf("result = %+v, want success", result)
		}
		if got, _ := result.Output["content"].(string); got != "" {
			t.Errorf("content = %q, want no answer", got)
		}
		if got := result.Output["reasoning_content"]; got != "the reasoning" {
			t.Errorf("reasoning_content = %v, want the separate reasoning", got)
		}
		if len(stream.chunks) > 0 && strings.Join(stream.chunks, "") != "" {
			t.Errorf("answer chunks = %v, want no reasoning", stream.chunks)
		}
	})

	t.Run("content present ignores thinking", func(t *testing.T) {
		body := `{"message":{"role":"assistant","content":"the answer","thinking":"the reasoning"},` +
			`"done":true}`
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if serveReadinessProbe(w, r) {
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()

		h := NewLLMInferenceHandler()
		h.baseURLs["ollama"] = ts.URL

		stream := &MockStreamWriter{}
		job := &Job{
			ID:   "job-ollama-thinking-ignored",
			Type: JobTypeLLMInference,
			Payload: map[string]any{
				"model":    "m",
				"backend":  "ollama",
				"messages": []map[string]any{{"role": "user", "content": "hi"}},
			},
		}
		result, err := h.Execute(context.Background(), job, stream)
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if got, _ := result.Output["content"].(string); got != "the answer" {
			t.Errorf("content = %q, want the visible answer \"the answer\" (thinking must not override)", got)
		}
		if got := result.Output["reasoning_content"]; got != "the reasoning" {
			t.Errorf("reasoning_content = %v, want the separate reasoning", got)
		}
	})
}

// Ollama's streamed thinking remains separate when no answer arrives.
func TestLLMInferenceHandler_OllamaStreamingThinkingFallback(t *testing.T) {
	frames := []string{
		`{"message":{"role":"assistant","content":"","thinking":"think "},"done":false}`,
		`{"message":{"role":"assistant","content":"","thinking":"harder"},"done":false}`,
		`{"message":{"role":"assistant","content":""},"done":true,"prompt_eval_count":7,"eval_count":3}`,
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveReadinessProbe(w, r) {
			return
		}
		for _, f := range frames {
			_, _ = w.Write([]byte(f + "\n"))
		}
	}))
	defer ts.Close()

	h := NewLLMInferenceHandler()
	h.baseURLs["ollama"] = ts.URL

	stream := &MockStreamWriter{}
	job := &Job{
		ID:   "job-ollama-streaming-thinking-fallback",
		Type: JobTypeLLMInference,
		Payload: map[string]any{
			"model":    "m",
			"backend":  "ollama",
			"stream":   true,
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		},
	}
	result, err := h.Execute(context.Background(), job, stream)
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result == nil || result.Status != JobStatusSuccess {
		t.Fatalf("result = %+v, want success", result)
	}
	if got, _ := result.Output["content"].(string); got != "" {
		t.Errorf("content = %q, want no answer", got)
	}
	if got := result.Output["reasoning_content"]; got != "think harder" {
		t.Errorf("reasoning_content = %v, want accumulated thinking", got)
	}
	if len(stream.chunks) != 0 {
		t.Errorf("answer chunks = %v, want none", stream.chunks)
	}
}

// --- Consolidated Trust Engine hook (citadel #1001, aceteam #8253 S1) ------

// trustEngineHookCase describes one of the ten buffered/streaming engine
// functions that can produce result.Output["content"], and how to drive a
// job through Execute so that function is the one that actually serves the
// request.
type trustEngineHookCase struct {
	name    string
	backend string
	stream  bool
	// messages, when true, makes the job payload carry `messages` (routing
	// to the chat-style function for backends that have one); otherwise the
	// job carries a bare `prompt` (routing to the prompt-style function).
	messages bool
	// serve writes the fake engine's response body for the given content,
	// in whatever shape (buffered JSON or streamed frames) that backend's
	// function expects.
	serve func(w http.ResponseWriter, content string)
}

var trustEngineHookCases = []trustEngineHookCase{
	{
		name: "vllm/bufferedCompletions", backend: "vllm", stream: false, messages: false,
		serve: func(w http.ResponseWriter, content string) {
			_, _ = w.Write([]byte(fmt.Sprintf(
				`{"choices":[{"text":%q,"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`,
				content)))
		},
	},
	{
		name: "vllm/streamCompletions", backend: "vllm", stream: true, messages: false,
		serve: func(w http.ResponseWriter, content string) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(fmt.Sprintf(`data: {"choices":[{"text":%q,"finish_reason":"stop"}]}`+"\n", content)))
			_, _ = w.Write([]byte("data: [DONE]\n"))
		},
	},
	{
		name: "ollama/bufferedOllama", backend: "ollama", stream: false, messages: false,
		serve: func(w http.ResponseWriter, content string) {
			_, _ = w.Write([]byte(fmt.Sprintf(`{"response":%q}`, content)))
		},
	},
	{
		name: "ollama/streamOllama", backend: "ollama", stream: true, messages: false,
		serve: func(w http.ResponseWriter, content string) {
			_, _ = w.Write([]byte(fmt.Sprintf(`{"response":%q,"done":true}`+"\n", content)))
		},
	},
	{
		name: "ollama/bufferedOllamaChat", backend: "ollama", stream: false, messages: true,
		serve: func(w http.ResponseWriter, content string) {
			_, _ = w.Write([]byte(fmt.Sprintf(`{"message":{"content":%q}}`, content)))
		},
	},
	{
		name: "ollama/streamOllamaChat", backend: "ollama", stream: true, messages: true,
		serve: func(w http.ResponseWriter, content string) {
			_, _ = w.Write([]byte(fmt.Sprintf(`{"message":{"content":%q},"done":true}`+"\n", content)))
		},
	},
	{
		name: "llamacpp/bufferedLlamaCpp", backend: "llamacpp", stream: false, messages: false,
		serve: func(w http.ResponseWriter, content string) {
			_, _ = w.Write([]byte(fmt.Sprintf(`{"content":%q}`, content)))
		},
	},
	{
		name: "llamacpp/streamLlamaCpp", backend: "llamacpp", stream: true, messages: false,
		serve: func(w http.ResponseWriter, content string) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(fmt.Sprintf(`data: {"content":%q,"stop":true}`+"\n", content)))
		},
	},
	{
		name: "llamacpp/bufferedChatCompletions", backend: "llamacpp", stream: false, messages: true,
		serve: func(w http.ResponseWriter, content string) {
			_, _ = w.Write([]byte(fmt.Sprintf(
				`{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, content)))
		},
	},
	{
		name: "llamacpp/streamChatCompletions", backend: "llamacpp", stream: true, messages: true,
		serve: func(w http.ResponseWriter, content string) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(fmt.Sprintf(`data: {"choices":[{"delta":{"content":%q},"finish_reason":"stop"}]}`+"\n", content)))
			_, _ = w.Write([]byte("data: [DONE]\n"))
		},
	},
}

// TestApplyTrustEngine_HookCoverageAcrossAllEnginePaths is citadel #1001's
// direct pin of #8253's proof plan item 2: for every one of the ten
// buffered/streaming engine functions that can produce
// result.Output["content"], a fake engine returns a fixed body and this
// asserts result.Output["trust_verdict"] and result.Output["aep_receipt"]
// are both present, and trust_verdict's output_sha256 equals sha256 of
// result.Output["content"].
//
// Mutation-testing note: with the OLD (pre-#1001) design -- a hook
// duplicated inside each of the ten functions -- "remove the call from one
// path" was a distinct mutation per subtest. This file's design consolidates
// all ten into ONE call (Execute's h.applyTrustEngine(...), see llm_inference.go)
// specifically so that mistake can no longer happen per-path: deleting that
// one call fails EVERY subtest below simultaneously, which
// TestApplyTrustEngine_NoopWithoutHook below pins directly against
// applyTrustEngine itself (call it, or don't -- there is no third, partial
// state), and every subtest here already fails closed if the call is ever
// deleted from Execute, wired, or gated wrong.
func TestApplyTrustEngine_HookCoverageAcrossAllEnginePaths(t *testing.T) {
	t.Setenv(groundingGuardrailEnvVar, "1")
	t.Setenv(signAEPReceiptsEnvVar, "1")

	const content = "hello world, nothing numeric here"

	for _, tc := range trustEngineHookCases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveReadinessProbe(w, r) {
					return
				}
				tc.serve(w, content)
			}))
			defer ts.Close()

			signer := newFakeAEPSigner(t)
			h := NewLLMInferenceHandler().WithSigner(signer).WithFabricNodeIDResolver(func() string { return "" })
			h.baseURLs[tc.backend] = ts.URL

			payload := map[string]any{
				"model":   "m",
				"backend": tc.backend,
				"stream":  tc.stream,
			}
			if tc.messages {
				payload["messages"] = []map[string]any{{"role": "user", "content": "say hello"}}
			} else {
				payload["prompt"] = "say hello"
			}

			job := &Job{ID: "job-" + tc.name, Type: JobTypeLLMInference, Payload: payload}
			result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			if result == nil || result.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, want success", result)
			}

			gotContent, _ := result.Output["content"].(string)
			if gotContent != content {
				t.Fatalf("Output content = %q, want %q", gotContent, content)
			}

			verdict, ok := result.Output["trust_verdict"].(map[string]any)
			if !ok {
				t.Fatalf("Output[\"trust_verdict\"] = %#v, want map[string]any -- hook did not run for %s", result.Output["trust_verdict"], tc.name)
			}
			wantDigest := sha256Hex(content)
			if got := verdict["output_sha256"]; got != wantDigest {
				t.Errorf("trust_verdict[\"output_sha256\"] = %v, want %v", got, wantDigest)
			}
			if action, _ := verdict["action"].(string); action != "pass" {
				t.Errorf(`trust_verdict["action"] = %q, want "pass" (benign content)`, action)
			}
			checks, ok := verdict["checks"].([]map[string]any)
			wantNames := []string{"grounding", "secrets", "pii", "ferpa"}
			if !ok || len(checks) != len(wantNames) {
				t.Fatalf(`trust_verdict["checks"] = %#v, want %d entries (grounding + 3 detectors)`, verdict["checks"], len(wantNames))
			}
			for i, n := range wantNames {
				if checks[i]["name"] != n {
					t.Errorf(`trust_verdict["checks"][%d]["name"] = %v, want %q`, i, checks[i]["name"], n)
				}
			}
			if _, ok := verdict["verdict_hash"].(string); !ok {
				t.Errorf(`trust_verdict["verdict_hash"] = %#v, want a string`, verdict["verdict_hash"])
			}
			// The unsigned trust_verdict now also carries the content-binding
			// digests (aceteam #8253 S3, design §7.2): policy_hash is the interim
			// empty-policy hash and input_sha256 is present.
			if got := verdict["policy_hash"]; got != aep.EmptyPolicyHash {
				t.Errorf(`trust_verdict["policy_hash"] = %v, want %q`, got, aep.EmptyPolicyHash)
			}
			if _, ok := verdict["input_sha256"].(string); !ok {
				t.Errorf(`trust_verdict["input_sha256"] = %#v, want a string`, verdict["input_sha256"])
			}

			receiptMap, present := result.Output["aep_receipt"].(map[string]any)
			if !present {
				t.Errorf("Output = %+v, want an aep_receipt map -- hook did not run for %s", result.Output, tc.name)
			} else {
				// Proof-plan item 2: the receipt is v2 and its output_sha256
				// binds the exact content this path produced.
				if receiptMap["receipt_version"] != "2" {
					t.Errorf(`aep_receipt["receipt_version"] = %v, want "2"`, receiptMap["receipt_version"])
				}
				if got := receiptMap["output_sha256"]; got != wantDigest {
					t.Errorf(`aep_receipt["output_sha256"] = %v, want %v (sha256Hex of Output["content"])`, got, wantDigest)
				}
			}
		})
	}
}

// TestApplyTrustEngine_NoopWithoutHook is the direct unit pin for
// applyTrustEngine's own no-op guard conditions, independent of any real
// engine or Execute() dispatch -- the fast-fail counterpart to the
// mutation-testing note above: this is what actually fails if
// applyTrustEngine's call in Execute is ever deleted, if its guard grows a
// bug, or if it is called on the wrong kind of result.
func TestApplyTrustEngine_NoopWithoutHook(t *testing.T) {
	t.Setenv(groundingGuardrailEnvVar, "1")
	t.Setenv(signAEPReceiptsEnvVar, "1")
	h := NewLLMInferenceHandler().WithSigner(newFakeAEPSigner(t)).WithFabricNodeIDResolver(func() string { return "" })
	payload := &jobs.LLMInferencePayload{Backend: "vllm", Model: "m", Prompt: "hi"}

	t.Run("nil result", func(t *testing.T) {
		h.applyTrustEngine(payload, "job-1", nil) // must not panic
	})

	t.Run("failure result untouched", func(t *testing.T) {
		result := h.failure(fmt.Errorf("boom"))
		before := fmt.Sprintf("%v", result.Output)
		h.applyTrustEngine(payload, "job-2", result)
		if got := fmt.Sprintf("%v", result.Output); got != before {
			t.Errorf("failure Output mutated: got %v, want unchanged %v", got, before)
		}
		if _, present := result.Output["trust_verdict"]; present {
			t.Errorf("Output = %+v, want no trust_verdict on a failure result", result.Output)
		}
	})

	t.Run("model_warming result untouched (no content key)", func(t *testing.T) {
		result := h.warming("m", 5, 0, "m")
		before := fmt.Sprintf("%v", result.Output)
		h.applyTrustEngine(payload, "job-3", result)
		if got := fmt.Sprintf("%v", result.Output); got != before {
			t.Errorf("warming Output mutated: got %v, want unchanged %v", got, before)
		}
	})

	t.Run("success result with content, guardrail disabled", func(t *testing.T) {
		t.Setenv(groundingGuardrailEnvVar, "0")
		result := h.success(map[string]any{"content": "hi there"})
		h.applyTrustEngine(payload, "job-4", result)
		if _, present := result.Output["trust_verdict"]; present {
			t.Errorf("Output = %+v, want no trust_verdict when the guardrail is off", result.Output)
		}
		if _, present := result.Output["aep_receipt"]; present {
			t.Errorf("Output = %+v, want no aep_receipt when the guardrail is off", result.Output)
		}
	})
}

// TestApplyTrustEngine_DetectorChecksRegistered pins #8253 S6's contract at the
// worker seam: with the guardrail on, trust_verdict.checks[] carries grounding
// plus the three pure detectors (secrets/pii/ferpa) and a verdict_hash; a
// content-borne secret flips the aggregate action to flag; and with the
// guardrail off the whole trust_verdict (verdict_hash and detector checks
// included) is absent, byte-identical to before S6. Signing is turned off here
// to isolate the verdict from the aep_receipt path.
func TestApplyTrustEngine_DetectorChecksRegistered(t *testing.T) {
	t.Setenv(signAEPReceiptsEnvVar, "0")
	h := NewLLMInferenceHandler()
	payload := &jobs.LLMInferencePayload{Backend: "vllm", Model: "m", Prompt: "say hello"}

	t.Run("all four checks + verdict_hash present when guardrail on", func(t *testing.T) {
		t.Setenv(groundingGuardrailEnvVar, "1")
		const answer = "hello world, nothing sensitive here"
		result := h.success(map[string]any{
			"content":           answer,
			"reasoning_content": "separate model reasoning",
		})
		h.applyTrustEngine(payload, "job-a", result)

		verdict, ok := result.Output["trust_verdict"].(map[string]any)
		if !ok {
			t.Fatalf("trust_verdict = %#v, want map", result.Output["trust_verdict"])
		}
		checks, ok := verdict["checks"].([]map[string]any)
		wantNames := []string{"grounding", "secrets", "pii", "ferpa"}
		if !ok || len(checks) != len(wantNames) {
			t.Fatalf("checks = %#v, want %d entries", verdict["checks"], len(wantNames))
		}
		for i, n := range wantNames {
			if checks[i]["name"] != n {
				t.Errorf("checks[%d][name] = %v, want %q", i, checks[i]["name"], n)
			}
		}
		if _, ok := verdict["verdict_hash"].(string); !ok {
			t.Errorf("verdict_hash = %#v, want a string", verdict["verdict_hash"])
		}
		if got := verdict["output_sha256"]; got != sha256Hex(answer) {
			t.Errorf("output hash = %v, want digest of answer content only", got)
		}
		if verdict["action"] != "pass" {
			t.Errorf("action = %v, want pass (benign content)", verdict["action"])
		}
	})

	t.Run("secret in output flips aggregate action to flag", func(t *testing.T) {
		t.Setenv(groundingGuardrailEnvVar, "1")
		result := h.success(map[string]any{"content": "token: -----BEGIN RSA PRIVATE KEY-----"})
		h.applyTrustEngine(payload, "job-b", result)
		verdict := result.Output["trust_verdict"].(map[string]any)
		if verdict["action"] != "flag" {
			t.Errorf("action = %v, want flag", verdict["action"])
		}
		checks := verdict["checks"].([]map[string]any)
		var secrets map[string]any
		for _, c := range checks {
			if c["name"] == "secrets" {
				secrets = c
			}
		}
		if secrets == nil || secrets["action"] != "flag" {
			t.Errorf("secrets check = %#v, want action=flag", secrets)
		}
	})

	t.Run("no trust_verdict at all when guardrail off", func(t *testing.T) {
		t.Setenv(groundingGuardrailEnvVar, "0")
		result := h.success(map[string]any{"content": "token: -----BEGIN RSA PRIVATE KEY-----"})
		h.applyTrustEngine(payload, "job-c", result)
		if _, present := result.Output["trust_verdict"]; present {
			t.Errorf("Output = %+v, want no trust_verdict (and thus no verdict_hash) when guardrail off", result.Output)
		}
	})
}

func TestLLMInferenceOnlyBackendsRefusesUnlistedAndDefaultPorts(t *testing.T) {
	h := NewLLMInferenceHandler().WithOnlyBackends(map[string]string{})
	for _, backend := range []string{"vllm", "ollama", "llamacpp", "sglang", "bonsai", "unlimited-ocr"} {
		job := &Job{ID: "j", Payload: map[string]any{"backend": backend, "model": "m", "prompt": "hi", "target_node": "synthetic-node"}}
		res, err := h.Execute(context.Background(), job, &MockStreamWriter{})
		if err != nil {
			t.Fatal(err)
		}
		if res == nil || res.Status != JobStatusFailure || !strings.Contains(res.Error.Error(), "not available") {
			t.Fatalf("%s: expected a refusal, got %+v", backend, res)
		}
	}
}
