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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/worklock"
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

func TestHostHoldWaitsForCancelledLaunchToStop(t *testing.T) {
	launched := make(chan struct{})
	finish := make(chan struct{})
	stopped := make(chan struct{})
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		close(launched)
		<-finish
		return &RunningEngine{Stop: func() { close(stopped) }}, nil
	})
	fixture.host.Load()
	<-launched
	held := make(chan struct{})
	go func() { fixture.host.Hold(); close(held) }()
	deadline := time.Now().Add(5 * time.Second)
	for !fixture.host.Status().Held {
		if time.Now().After(deadline) {
			t.Fatal("hold did not start")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-held:
		t.Fatal("hold returned before launch completed")
	default:
	}
	close(finish)
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("hold did not finish")
	}
	select {
	case <-stopped:
	default:
		t.Fatal("hold returned before the cancelled engine stopped")
	}
	if status := fixture.host.Status(); !status.Held || status.State != HostUnloaded {
		t.Fatalf("hold status = %+v", status)
	}
}

func TestHostUnloadWaitsForCancelledLaunchToStop(t *testing.T) {
	launched := make(chan struct{})
	finish := make(chan struct{})
	stopped := make(chan struct{})
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		close(launched)
		<-finish
		return &RunningEngine{Stop: func() { close(stopped) }}, nil
	})
	fixture.host.Load()
	<-launched
	unloaded := make(chan struct{})
	go func() { fixture.host.Unload(); close(unloaded) }()
	deadline := time.Now().Add(5 * time.Second)
	for fixture.host.Status().State != HostUnloaded {
		if time.Now().After(deadline) {
			t.Fatal("unload did not start")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-unloaded:
		t.Fatal("unload returned before launch completed")
	default:
	}
	close(finish)
	select {
	case <-unloaded:
	case <-time.After(5 * time.Second):
		t.Fatal("unload did not finish")
	}
	select {
	case <-stopped:
	default:
		t.Fatal("unload returned before the cancelled engine stopped")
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
	lock, err := worklock.AcquireFile(filepath.Join(dir, HostLockFileName), "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lock.Release)
	if err := writePrivateFileAtomic(dir, HostControlKeyFileName, []byte(testControlKey+"\n")); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(fixture.addr)
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteHostState(dir, HostState{Version: 1, PID: os.Getpid(), Port: portNumber,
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

func TestControlHostRefusesStaleOrMismatchedLock(t *testing.T) {
	dir := t.TempDir()
	var captured atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.Store(r.Header.Get("Authorization") != "")
	}))
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFileAtomic(dir, HostControlKeyFileName, []byte(testControlKey+"\n")); err != nil {
		t.Fatal(err)
	}
	writeState := func(pid int) {
		t.Helper()
		if err := WriteHostState(dir, HostState{Version: 1, PID: pid, Port: portNumber,
			Model: "fixture-model", KeyFile: filepath.Join(dir, HostKeyFileName)}); err != nil {
			t.Fatal(err)
		}
	}
	writeState(os.Getpid())
	if _, err := ControlHost(context.Background(), dir, HostControlStatus); !errors.Is(err, ErrHostNotRunning) {
		t.Fatalf("stale state: %v", err)
	}
	lock, err := worklock.AcquireFile(filepath.Join(dir, HostLockFileName), "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	writeState(os.Getpid() + 1)
	if _, err := ControlHost(context.Background(), dir, HostControlStatus); !errors.Is(err, ErrHostNotRunning) {
		t.Fatalf("mismatched PID: %v", err)
	}
	lock.Release()
	if captured.Load() {
		t.Fatal("sent control key to an unverified port")
	}
}

func TestControlHostClosesConnectionAfterResponse(t *testing.T) {
	dir := t.TempDir()
	closed := make(chan struct{}, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"unloaded","model":"fixture-model","restarts":0}`))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	server.Start()
	defer server.Close()
	lock, err := worklock.AcquireFile(filepath.Join(dir, HostLockFileName), "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	portNumber, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteHostState(dir, HostState{Version: 1, PID: os.Getpid(), Port: portNumber,
		Model: "fixture-model", KeyFile: filepath.Join(dir, HostKeyFileName)}); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFileAtomic(dir, HostControlKeyFileName, []byte(testControlKey+"\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := ControlHost(context.Background(), dir, HostControlStatus); err != nil {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("control client left an idle connection open")
	}
}

func TestRotateHostControlKeyChangesEachLaunch(t *testing.T) {
	dir := t.TempDir()
	first, path, err := RotateHostControlKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, nextPath, err := RotateHostControlKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	read, err := ReadHostKey(path)
	if err != nil || first == second || second != read || path != nextPath {
		t.Fatal("control key did not rotate or could not be read")
	}
}
