package cmd

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
)

func TestServeLocalModelHostPublishesStateAndServesWithKey(t *testing.T) {
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer engine-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"served"}}]}`)
	}))
	defer engine.Close()
	done := make(chan struct{})
	launch := func(context.Context, func(int)) (*localmodels.RunningEngine, error) {
		return &localmodels.RunningEngine{Port: engine.Listener.Addr().(*net.TCPAddr).Port,
			Key: "engine-key", Done: done, Stop: func() {}, Log: func() string { return "" }}, nil
	}
	parent := t.TempDir()
	stateDir := filepath.Join(parent, "state", "models")
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() {
		finished <- serveLocalModelHost(ctx, stateDir, "fixture-model", time.Hour, launch, io.Discard)
	}()
	var state localmodels.HostState
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		if state, err = localmodels.ReadHostState(stateDir); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("state file never published: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := serveLocalModelHost(context.Background(), stateDir, "fixture-model", time.Hour, launch, io.Discard); err == nil ||
		!strings.Contains(err.Error(), "already running") {
		t.Fatalf("second host error = %v, want lock refusal", err)
	}
	key, err := localmodels.ReadHostKey(state.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	var body string
	deadline = time.Now().Add(5 * time.Second)
	for {
		request, _ := http.NewRequest(http.MethodPost, state.Endpoint()+"/chat/completions",
			strings.NewReader(`{"model":"fixture-model","messages":[]}`))
		request.Header.Set("Authorization", "Bearer "+key)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode == http.StatusOK {
			body = string(data)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("host never served: %d %s", response.StatusCode, data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(body, "served") {
		t.Fatalf("body = %s", body)
	}
	cancel()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("host did not stop")
	}
	if _, err := os.Stat(filepath.Join(stateDir, localmodels.HostStateFileName)); !os.IsNotExist(err) {
		t.Fatalf("state file left behind: %v", err)
	}
}

func TestLocalModelAliasPrefersExplicitAndRefusesPaths(t *testing.T) {
	if got, err := localModelAlias(`C:\Users\someone\m-00001-of-00002.gguf`, ""); err != nil || got != "m" {
		t.Fatalf("derived alias = %q, %v", got, err)
	}
	if got, err := localModelAlias("x.gguf", "qwen4-35b"); err != nil || got != "qwen4-35b" {
		t.Fatalf("explicit alias = %q, %v", got, err)
	}
	if _, err := localModelAlias("x.gguf", `C:\path`); err == nil {
		t.Fatal("path accepted as alias")
	}
}
