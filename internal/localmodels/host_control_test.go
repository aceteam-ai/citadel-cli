package localmodels

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func controlAs(key string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }
}

func TestHostHoldUnloadsAndRefusesLoadsUntilRelease(t *testing.T) {
	engine := newFakeEngine(t)
	var stopped atomic.Bool
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		running := engine.running()
		running.Stop = func() { stopped.Store(true) }
		return running, nil
	})
	fixture.host.Load()
	waitHostState(t, fixture.host, HostReady)

	response, body := fixture.do(t, http.MethodPost, "/control/hold", "", controlAs(testControlKey))
	if response.StatusCode != http.StatusOK || !strings.Contains(body, `"held":true`) {
		t.Fatalf("hold = %d %s", response.StatusCode, body)
	}
	if !stopped.Load() {
		t.Fatal("hold returned before the engine was stopped")
	}
	status := fixture.host.Status()
	if status.State != HostUnloaded || !status.Held || status.Reason != HostReasonHeld {
		t.Fatalf("status after hold = %+v", status)
	}

	response, body = fixture.do(t, http.MethodPost, "/v1/chat/completions", chatBody, nil)
	if response.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "model_held") {
		t.Fatalf("request while held = %d %s", response.StatusCode, body)
	}
	fixture.host.Load()
	time.Sleep(20 * time.Millisecond)
	if n := fixture.launches.Load(); n != 1 {
		t.Fatalf("a load started while held: launches = %d", n)
	}

	response, body = fixture.do(t, http.MethodPost, "/control/release", "", controlAs(testControlKey))
	if response.StatusCode != http.StatusOK || strings.Contains(body, `"held"`) {
		t.Fatalf("release = %d %s", response.StatusCode, body)
	}
	if status := fixture.host.Status(); status.State != HostUnloaded || status.Reason != "" {
		t.Fatalf("release loaded or kept the hold reason: %+v", status)
	}
	response, body = fixture.do(t, http.MethodPost, "/v1/chat/completions", chatBody, nil)
	if response.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "model_warming") {
		t.Fatalf("request after release = %d %s, want model_warming", response.StatusCode, body)
	}
	waitHostState(t, fixture.host, HostReady)
}

func TestHostUnloadFreesEngineAndNextRequestReloads(t *testing.T) {
	engine := newFakeEngine(t)
	var stops atomic.Int32
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		running := engine.running()
		running.Stop = func() { stops.Add(1) }
		return running, nil
	})
	fixture.host.Load()
	waitHostState(t, fixture.host, HostReady)
	response, body := fixture.do(t, http.MethodPost, "/control/unload", "", controlAs(testControlKey))
	if response.StatusCode != http.StatusOK || !strings.Contains(body, `"state":"unloaded"`) || stops.Load() != 1 {
		t.Fatalf("unload = %d %s, stops = %d", response.StatusCode, body, stops.Load())
	}
	fixture.do(t, http.MethodPost, "/v1/chat/completions", chatBody, nil)
	waitHostState(t, fixture.host, HostReady)
	if n := fixture.launches.Load(); n != 2 {
		t.Fatalf("launches = %d, want a reload", n)
	}
}

func TestHostHoldAbandonsLoadInProgress(t *testing.T) {
	launched := make(chan struct{})
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		close(launched)
		time.Sleep(50 * time.Millisecond)
		return nil, errors.New("crashed while loading")
	})
	fixture.host.Load()
	<-launched
	fixture.host.Hold()
	time.Sleep(100 * time.Millisecond)
	status := fixture.host.Status()
	if status.State != HostUnloaded || !status.Held || fixture.launches.Load() != 1 {
		t.Fatalf("a held host retried a load: %+v launches=%d", status, fixture.launches.Load())
	}
}

func TestHostControlNeedsTheControlKey(t *testing.T) {
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		return nil, errors.New("must not launch")
	})
	for name, edit := range map[string]func(*http.Request){
		"inference key": controlAs(testHostKey),
		"no key":        func(r *http.Request) { r.Header.Del("Authorization") },
		"browser": func(r *http.Request) {
			controlAs(testControlKey)(r)
			r.Header.Set("Origin", "https://example.test")
		},
	} {
		response, _ := fixture.do(t, http.MethodPost, "/control/hold", "", edit)
		if response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden {
			t.Errorf("%s: status = %d, want refusal", name, response.StatusCode)
		}
	}
	if fixture.host.Status().Held {
		t.Fatal("a refused control request held the host")
	}
	response, _ := fixture.do(t, http.MethodPost, "/v1/chat/completions", chatBody, controlAs(testControlKey))
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("control key on the inference route = %d, want 401", response.StatusCode)
	}
	response, _ = fixture.do(t, http.MethodGet, "/control/hold", "", controlAs(testControlKey))
	if response.StatusCode != http.StatusNotFound || fixture.host.Status().Held {
		t.Fatalf("GET hold = %d, want 404 and no hold", response.StatusCode)
	}
}

func TestHostWithoutControlKeyHasNoControlRoutes(t *testing.T) {
	host, err := NewHost(HostConfig{Alias: "fixture-model", Key: testHostKey,
		Launch: func(context.Context) (*RunningEngine, error) { return nil, errors.New("no") }})
	if err != nil {
		t.Fatal(err)
	}
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4567}
	if err := host.SetListenAddr(addr); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{testHostKey, ""} {
		request := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4567/control/hold", nil)
		request.Header.Set("Authorization", "Bearer "+key)
		recorder := httptest.NewRecorder()
		host.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusNotFound || host.Status().Held {
			t.Fatalf("control route without a control key = %d", recorder.Code)
		}
	}
}

func TestNewHostRefusesWeakOrSharedControlKey(t *testing.T) {
	launch := func(context.Context) (*RunningEngine, error) { return nil, errors.New("no") }
	for _, key := range []string{testHostKey, "short"} {
		if _, err := NewHost(HostConfig{Alias: "fixture-model", Key: testHostKey,
			ControlKey: key, Launch: launch}); err == nil {
			t.Fatalf("control key %q accepted", key)
		}
	}
}

func TestControlHostUsesStateAndControlKey(t *testing.T) {
	dir := t.TempDir()
	if _, err := ControlHost(context.Background(), dir, HostControlHold); !errors.Is(err, ErrHostNotRunning) {
		t.Fatalf("no host: err = %v", err)
	}
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		return nil, errors.New("must not launch")
	})
	if err := writePrivateFileAtomic(dir, HostControlKeyFileName, []byte(testControlKey+"\n")); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(fixture.addr)
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteHostState(dir, HostState{Version: 1, PID: 1, Port: portNumber,
		Model: "fixture-model", KeyFile: filepath.Join(dir, HostKeyFileName)}); err != nil {
		t.Fatal(err)
	}
	status, err := ControlHost(context.Background(), dir, HostControlHold)
	if err != nil || !status.Held || !fixture.host.Status().Held {
		t.Fatalf("hold = %+v, %v", status, err)
	}
	status, err = ControlHost(context.Background(), dir, HostControlRelease)
	if err != nil || status.Held {
		t.Fatalf("release = %+v, %v", status, err)
	}
	if _, err := ControlHost(context.Background(), dir, "delete"); err == nil {
		t.Fatal("unknown action accepted")
	}
}
