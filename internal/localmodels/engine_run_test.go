package localmodels

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWindowsEngineCommandUsesVerifiedBinAndScrubsBackendEnvironment(t *testing.T) {
	t.Setenv("GGML_BACKEND_PATH", `C:\unverified`)
	t.Setenv("LLAMA_TEST_PATH", `C:\unverified`)
	server := filepath.Join(t.TempDir(), "bin", "llama-server.exe")
	command := windowsEngineCommand(context.Background(), server, "--version")
	if command.Dir != filepath.Dir(server) {
		t.Fatalf("working directory = %q, want verified bin directory", command.Dir)
	}
	for _, item := range command.Env {
		upper := strings.ToUpper(item)
		if strings.HasPrefix(upper, "GGML_") || strings.HasPrefix(upper, "LLAMA_") {
			t.Fatalf("untrusted backend environment retained: %q", item)
		}
	}
}

func TestWindowsEngineRunArgsFixLoopbackAuthAndDisableTools(t *testing.T) {
	got, err := WindowsEngineRunArgs(`C:\models\model.gguf`, `C:\private\key.txt`, 41987)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--model", `C:\models\model.gguf`,
		"--host", "127.0.0.1",
		"--port", "41987",
		"--api-key-file", `C:\private\key.txt`,
		"--cors-origins", "localhost",
		"--no-cors-credentials", "--no-webui", "--no-agent", "--no-ui-mcp-proxy",
		"--ctx-size", "32768",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("WindowsEngineRunArgs() = %q, want %q", got, want)
	}
}

func TestWaitForWindowsEngineRequiresReadyHealth(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" || r.Header.Get("Authorization") != "" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	server.Listener = listener
	server.Start()
	defer server.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if err, exited := waitForWindowsEngine(t.Context(), port, make(chan error)); err != nil || exited {
		t.Fatalf("readiness error = %v, exited = %v", err, exited)
	}
	done := make(chan error, 1)
	done <- errors.New("child failed")
	if err, exited := waitForWindowsEngine(t.Context(), port, done); err == nil || !exited {
		t.Fatalf("early child exit error = %v, exited = %v", err, exited)
	}
}

func TestWaitForWindowsEngineRejectsForeignHealthWhenChildExits(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		done <- errors.New("engine bind failed")
		w.WriteHeader(http.StatusOK)
	}))
	server.Listener = listener
	server.Start()
	defer server.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if err, exited := waitForWindowsEngine(t.Context(), port, done); err == nil || !exited {
		t.Fatalf("foreign health accepted: error=%v exited=%v", err, exited)
	}
}
