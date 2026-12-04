package localmodels

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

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
		if r.URL.Path != "/health" || r.Header.Get("Authorization") != "Bearer fixture-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	server.Listener = listener
	server.Start()
	defer server.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if err, exited := waitForWindowsEngine(t.Context(), port, "fixture-key", make(chan error)); err != nil || exited {
		t.Fatalf("readiness error = %v, exited = %v", err, exited)
	}
	done := make(chan error, 1)
	done <- errors.New("child failed")
	if err, exited := waitForWindowsEngine(t.Context(), port, "fixture-key", done); err == nil || !exited {
		t.Fatalf("early child exit error = %v, exited = %v", err, exited)
	}
}
