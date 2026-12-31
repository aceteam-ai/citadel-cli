package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// citadel-cli#2613: Basalt answers 404 to a model name other than its one pack,
// so the request must carry no model. It must also wait for /health.
func TestLLMInferenceBasalt(t *testing.T) {
	short := engineReadyBudgetOverride
	budget := engineReadyPollEvery
	engineReadyBudgetOverride = &budget
	t.Cleanup(func() { engineReadyBudgetOverride = short })

	for _, tc := range []struct {
		name    string
		loading bool
		input   map[string]any
		path    string
		reply   string
	}{
		{"chat", false, map[string]any{"messages": []map[string]any{{"role": "user", "content": "hi"}}},
			"/v1/chat/completions", `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`},
		{"prompt", false, map[string]any{"prompt": "hi"},
			"/v1/completions", `{"choices":[{"text":"ok","finish_reason":"stop"}]}`},
		{"loading", true, map[string]any{"prompt": "hi"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var path string
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health" {
					if tc.loading {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					return
				}
				path = r.URL.Path
				_ = json.NewDecoder(r.Body).Decode(&body)
				_, _ = w.Write([]byte(tc.reply))
			}))
			defer srv.Close()
			h := NewLLMInferenceHandler()
			h.baseURLs["basalt"] = srv.URL
			payload := map[string]any{"model": "org/Some-Basalt", "backend": "basalt"}
			for k, v := range tc.input {
				payload[k] = v
			}
			res, err := h.Execute(context.Background(), &Job{ID: "j", Type: JobTypeLLMInference, Payload: payload}, &MockStreamWriter{})
			if err != nil || res.Status != JobStatusSuccess {
				t.Fatalf("result = %+v, %v", res, err)
			}
			if path != tc.path {
				t.Errorf("path = %q, want %q", path, tc.path)
			}
			if tc.loading {
				if res.Output["status"] != "model_warming" || res.Output["model"] != "org/Some-Basalt" {
					t.Errorf("output = %v, want a warming result naming the model", res.Output)
				}
				return
			}
			if _, sent := body["model"]; sent || res.Output["content"] != "ok" {
				t.Errorf("body = %v, output = %v", body, res.Output)
			}
		})
	}
}
