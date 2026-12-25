package localmodels

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func fakeEngineSpec(t *testing.T) EngineLaunchSpec {
	t.Helper()
	state := t.TempDir()
	keyFile := filepath.Join(state, "key.txt")
	if err := os.WriteFile(keyFile, []byte("fixture-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	model := filepath.Join(state, "model.gguf")
	if err := os.WriteFile(model, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return EngineLaunchSpec{Server: self, Model: model, Alias: "fixture-model", KeyFile: keyFile, Key: "fixture-key"}
}

func TestLaunchEngineServesThroughHostAndStops(t *testing.T) {
	t.Setenv("CITADEL_LOCALMODELS_FAKE_ENGINE", "1")
	spec := fakeEngineSpec(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	engine, err := LaunchEngine(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	host, err := NewHost(HostConfig{Alias: spec.Alias, Key: testHostKey,
		Launch: func(context.Context, func(int)) (*RunningEngine, error) { return engine, nil }})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := host.SetListenAddr(listener.Addr()); err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: host, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	host.Load()
	waitHostState(t, host, HostReady)
	fixture := &hostFixture{host: host, addr: listener.Addr().String()}
	response, body := fixture.do(t, http.MethodPost, "/v1/chat/completions", chatBody, nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("chat through host = %d %s", response.StatusCode, body)
	}
	host.Close()
	select {
	case <-engine.Done:
	case <-time.After(5 * time.Second):
		t.Fatal("engine still running after the host closed")
	}
	if _, err := http.Get("http://127.0.0.1:" + strconv.Itoa(engine.Port) + "/health"); err == nil {
		t.Fatal("engine port still answers after close")
	}
}

func TestLaunchEngineReportsOutOfMemoryOutput(t *testing.T) {
	t.Setenv("CITADEL_LOCALMODELS_FAKE_ENGINE", "1")
	t.Setenv("CITADEL_LOCALMODELS_FAKE_ENGINE_OOM", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := LaunchEngine(ctx, fakeEngineSpec(t))
	var launchErr *EngineLaunchError
	if !errors.As(err, &launchErr) || !EngineOutOfMemory(launchErr.Log) {
		t.Fatalf("launch error = %v, want an out-of-memory launch error", err)
	}
}

// Another process holds the engine's port and answers its health check while
// the engine is alive but has not bound yet. It must never see the key.
func TestLaunchEngineKeepsTheKeyFromAnotherListener(t *testing.T) {
	t.Setenv("CITADEL_LOCALMODELS_FAKE_ENGINE", "1")
	t.Setenv("CITADEL_LOCALMODELS_FAKE_ENGINE_NO_BIND", "1")
	var probes, credentials atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		if r.Header.Get("Authorization") != "" {
			credentials.Add(1)
		}
	}))
	defer other.Close()
	old := pickEnginePort
	pickEnginePort = func() (int, error) { return other.Listener.Addr().(*net.TCPAddr).Port, nil }
	defer func() { pickEnginePort = old }()
	spec := fakeEngineSpec(t)
	spec.Progress = func(int) {}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	engine, err := LaunchEngine(ctx, spec)
	if err == nil {
		engine.Stop()
		t.Fatal("launched an engine that does not own its port")
	}
	if probes.Load() == 0 || credentials.Load() != 0 {
		t.Fatalf("other listener saw %d requests, %d with the key", probes.Load(), credentials.Load())
	}
}
