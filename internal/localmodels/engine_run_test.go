package localmodels

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWindowsEngineCommandUsesVerifiedBinAndScrubsBackendEnvironment(t *testing.T) {
	t.Setenv("GGML_BACKEND_PATH", `C:\unverified`)
	t.Setenv("LLAMA_TEST_PATH", `C:\unverified`)
	for _, name := range []string{
		"VK_LAYER_PATH", "VK_ICD_FILENAMES", "VK_ADD_LAYER_PATH",
		"VK_INSTANCE_LAYERS", "VK_DRIVER_FILES", "VK_ADD_DRIVER_FILES",
		"VK_LOADER_DEBUG", "vk_loader_drivers_select",
	} {
		t.Setenv(name, `C:\unverified`)
	}
	t.Setenv("CITADEL_LOCAL_TEST_UNRELATED", "keep")
	server := filepath.Join(t.TempDir(), "bin", "llama-server.exe")
	command := windowsEngineCommand(context.Background(), server, "--version")
	if command.Dir != filepath.Dir(server) {
		t.Fatalf("working directory = %q, want verified bin directory", command.Dir)
	}
	keptUnrelated := false
	for _, item := range command.Env {
		upper := strings.ToUpper(item)
		if strings.HasPrefix(upper, "GGML_") || strings.HasPrefix(upper, "LLAMA_") || strings.HasPrefix(upper, "VK_") {
			t.Fatalf("untrusted backend environment retained: %q", item)
		}
		if item == "CITADEL_LOCAL_TEST_UNRELATED=keep" {
			keptUnrelated = true
		}
	}
	if !keptUnrelated {
		t.Fatal("unrelated child environment variable was removed")
	}
	if os.Getenv("VK_LAYER_PATH") != `C:\unverified` {
		t.Fatal("parent Vulkan environment changed")
	}
}

func TestWindowsEngineRunArgsFixLoopbackAuthAndDisableTools(t *testing.T) {
	got, err := WindowsEngineRunArgs(`C:\models\model.gguf`, "model", `C:\private\key.txt`, 41987)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"--model", `C:\models\model.gguf`,
		"--alias", "model",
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
	if err, exited := waitForWindowsEngine(t.Context(), port, make(chan error), time.Minute); err != nil || exited {
		t.Fatalf("readiness error = %v, exited = %v", err, exited)
	}
	done := make(chan error, 1)
	done <- errors.New("child failed")
	if err, exited := waitForWindowsEngine(t.Context(), port, done, time.Minute); err == nil || !exited {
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
	if err, exited := waitForWindowsEngine(t.Context(), port, done, time.Minute); err == nil || !exited {
		t.Fatalf("foreign health accepted: error=%v exited=%v", err, exited)
	}
}
