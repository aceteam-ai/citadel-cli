package cmd

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
)

// TestLocalToolsReachNativeEngineWithItsKey runs the published record path
// end to end: the engine `citadel local models run` records is listed and
// chatted with using its key, and the key never goes to another engine.
func TestLocalToolsReachNativeEngineWithItsKey(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state", "models")
	keyPath, err := createLocalEngineKey(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(string(raw))

	var nativeChats int
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	native := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"qwen-test"}]}`)
		case "/v1/chat/completions":
			nativeChats++
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"native"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	native.Listener = listener
	native.Start()
	defer native.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	if err := localmodels.WriteEngineRecord(stateDir, localmodels.EngineRecord{
		Port: port, KeyFile: keyPath, Model: "qwen-test"}); err != nil {
		t.Fatal(err)
	}

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the native engine key reached another engine")
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"docker"}}]}`)
	}))
	defer other.Close()

	deps := localMCPDeps{
		chatLister: func() []gateway.ChatUpstream {
			return []gateway.ChatUpstream{{Engine: "bonsai", Port: 8210, Models: []string{"bonsai-27b"}}}
		},
		chatClient: newTestChatClient(other),
		nativeEngine: func(ctx context.Context) (*localmodels.NativeEngine, error) {
			return localmodels.ConnectNativeEngine(ctx, stateDir)
		},
	}
	tools := newLocalInferenceTools(deps)
	list, _ := findLocalTool(tools, "local_list_models")
	out, err := list.Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, localmodels.NativeEngineName) || !strings.Contains(out, "qwen-test") ||
		!strings.Contains(out, "bonsai-27b") {
		t.Fatalf("listing = %s", out)
	}
	if strings.Contains(out, key) {
		t.Fatal("listing contains the engine key")
	}

	chat, _ := findLocalTool(tools, "local_chat")
	out, err = chat.Call(context.Background(), json.RawMessage(`{"model":"qwen-test","prompt":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "native") || nativeChats != 1 {
		t.Fatalf("chat = %s, native chats %d", out, nativeChats)
	}
	out, err = chat.Call(context.Background(), json.RawMessage(`{"model":"bonsai-27b","prompt":"hi"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "docker") || nativeChats != 1 {
		t.Fatalf("chat = %s, native chats %d", out, nativeChats)
	}
}

// A stopped engine (record left behind by a kill) is not listed.
func TestLocalToolsSkipStaleNativeEngine(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "state", "models")
	keyPath, err := createLocalEngineKey(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	if err := localmodels.WriteEngineRecord(stateDir, localmodels.EngineRecord{
		Port: port, KeyFile: keyPath, Model: "qwen-test"}); err != nil {
		t.Fatal(err)
	}
	deps := localMCPDeps{
		nativeEngine: func(ctx context.Context) (*localmodels.NativeEngine, error) {
			return localmodels.ConnectNativeEngine(ctx, stateDir)
		},
	}
	list, _ := findLocalTool(newLocalInferenceTools(deps), "local_list_models")
	out, err := list.Call(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if out != "[]" {
		t.Fatalf("listing = %s", out)
	}
}
