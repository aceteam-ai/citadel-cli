package localmodels

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("CITADEL_LOCALMODELS_FAKE_ENGINE") == "1" {
		if err := runFakeEngine(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		return
	}
	os.Exit(m.Run())
}

func fakeArg(name string) string {
	for i, arg := range os.Args {
		if arg == name && i+1 < len(os.Args) {
			return os.Args[i+1]
		}
	}
	return ""
}

func runFakeEngine() error {
	if fakeArg("--host") != "127.0.0.1" || fakeArg("--cors-origins") != "localhost" ||
		fakeArg("--model") == "" || fakeArg("--api-key-file") == "" || fakeArg("--alias") == "" {
		return fmt.Errorf("missing fixed local launch settings")
	}
	if os.Getenv("CITADEL_LOCALMODELS_FAKE_ENGINE_OOM") == "1" {
		return fmt.Errorf("ggml_backend_cuda_buffer_type_alloc_buffer: cudaMalloc failed: out of memory")
	}
	for _, flag := range []string{"--no-webui", "--no-agent", "--no-ui-mcp-proxy", "--no-cors-credentials"} {
		if !strings.Contains(" "+strings.Join(os.Args, " ")+" ", " "+flag+" ") {
			return fmt.Errorf("missing %s", flag)
		}
	}
	key, err := os.ReadFile(fakeArg("--api-key-file"))
	if err != nil {
		return err
	}
	if os.Getenv("CITADEL_LOCALMODELS_FAKE_ENGINE_NO_BIND") == "1" {
		// Still starting up: alive, but not listening yet.
		time.Sleep(time.Minute)
		return nil
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", fakeArg("--port")))
	if err != nil {
		return err
	}
	return http.Serve(listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" && r.Header.Get("Authorization") == "" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+strings.TrimSpace(string(key)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"`+fakeArg("--alias")+`"}]}`)
			return
		}
		if r.URL.Path == "/v1/chat/completions" && r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"`+fakeArg("--alias")+`","choices":[{"message":{"content":"fake reply"}}]}`)
			return
		}
		http.NotFound(w, r)
	}))
}

func TestRunWindowsEngineFakeChildReadyAndCleanup(t *testing.T) {
	t.Setenv("CITADEL_LOCALMODELS_FAKE_ENGINE", "1")
	state := t.TempDir()
	keyFile := filepath.Join(state, "key.txt")
	if err := os.WriteFile(keyFile, []byte("fixture-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	model := filepath.Join(state, "model.gguf")
	if err := os.WriteFile(model, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	ready := make(chan struct{})
	finished := make(chan error, 1)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		finished <- RunWindowsEngine(ctx, self, model, "fixture-model", keyFile, port, io.Discard,
			func() error { close(ready); return nil })
	}()
	select {
	case <-ready:
	case err := <-finished:
		t.Fatalf("fake engine exited before readiness: %v", err)
	case <-ctx.Done():
		t.Fatal("fake engine did not become ready")
	}
	response, err := http.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated models status = %d", response.StatusCode)
	}
	request, err := http.NewRequest(http.MethodGet,
		"http://127.0.0.1:"+strconv.Itoa(port)+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer fixture-key")
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("authenticated models status = %d", response.StatusCode)
	}
	stop()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("stopped child error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fake engine child did not stop")
	}
}
