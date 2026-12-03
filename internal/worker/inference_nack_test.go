package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
)

func TestAPISourceUnservedNackRetainsRetryStatus(t *testing.T) {
	var stored map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/fabric/redis/kv" || r.Method != http.MethodPost {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var req struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Key != "job:synthetic:status" {
			t.Errorf("status key = %q", req.Key)
		}
		if err := json.Unmarshal([]byte(req.Value), &stored); err != nil {
			t.Error(err)
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	}))
	defer server.Close()
	source := &APISource{client: redisapi.NewClient(redisapi.ClientConfig{BaseURL: server.URL})}
	job := &Job{ID: "synthetic", Type: JobTypeLLMInference, Payload: map[string]any{"model": "synthetic-model"}}
	if err := source.Nack(context.Background(), job, &InferenceUnservedError{Cause: errors.New("synthetic refusal")}); err != nil {
		t.Fatal(err)
	}
	if stored["status"] != "retry" || stored["reason"] != "engine_not_serving" {
		t.Fatalf("retained status = %v", stored)
	}
	if _, leaked := stored["error"]; leaked {
		t.Fatalf("retry retained an error: %v", stored)
	}
}
