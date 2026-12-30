package cobrowsetask

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalModelSendsPlainJSONActionRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("wrong model route: %s %s", r.Method, r.URL.Path)
		}
		var request struct {
			Model       string `json:"model"`
			Stream      bool   `json:"stream"`
			Temperature int    `json:"temperature"`
			Messages    []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if request.Model != "fixture" || request.Stream || request.Temperature != 0 || len(request.Messages) != 2 ||
			request.Messages[0].Role != "system" || request.Messages[1].Role != "user" ||
			!strings.Contains(request.Messages[1].Content, "synthetic goal") {
			t.Errorf("incorrect model request: %+v", request)
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"action\":\"read\"}"}}],"usage":{"total_tokens":9}}`))
	}))
	defer server.Close()
	model, err := NewLocalModel(server.URL, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	raw, tokens, err := model.Next(context.Background(), StepRequest{Goal: "synthetic goal", Snapshot: Snapshot{URL: "https://example.test"}})
	if err != nil || string(raw) != `{"action":"read"}` || tokens != 9 {
		t.Fatalf("model action = %q, tokens = %d, error = %v", raw, tokens, err)
	}
}

func TestLocalModelRefusesNonlocalAndAmbiguousEndpoints(t *testing.T) {
	for _, endpoint := range []string{
		"https://127.0.0.1:11434", "http://example.test:11434", "http://localhost:11434",
		"http://127.0.0.1:11434/other", "http://user:pass@127.0.0.1:11434",
		"http://127.0.0.1:11434/?token=x", "http://0.0.0.0:11434",
	} {
		if _, err := NewLocalModel(endpoint, "fixture"); err == nil {
			t.Fatalf("accepted endpoint %q", endpoint)
		}
	}
}

func TestLocalModelRefusesRedirectAndOversizeReply(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("model redirect was followed")
	}))
	defer other.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	model, err := NewLocalModel(redirect.URL, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := model.Next(context.Background(), StepRequest{}); err == nil {
		t.Fatal("accepted a redirected model request")
	}
	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", maxModelReplyBytes+1)))
	}))
	defer large.Close()
	model, err = NewLocalModel(large.URL, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := model.Next(context.Background(), StepRequest{}); err == nil {
		t.Fatal("accepted an oversized model reply")
	}
}
