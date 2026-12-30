package localmodels

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

const testControlToken = "fedcba9876543210fedcba9876543210"

func setHostLockHolder(t *testing.T, held bool, pid int) {
	t.Helper()
	old := hostLockHolder
	hostLockHolder = func(string) (bool, int) { return held, pid }
	t.Cleanup(func() { hostLockHolder = old })
}

func publishFixture(t *testing.T, fixture *hostFixture) (string, *HostConnection) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "models")
	if err := platform.EnsurePrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	_, keyPath, err := EnsureHostKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(fixture.addr)
	number, _ := strconv.Atoi(port)
	if err := WriteHostState(dir, HostState{Version: 1, PID: 42, Port: number, Model: "fixture-model",
		KeyFile: keyPath, ControlToken: testControlToken}); err != nil {
		t.Fatal(err)
	}
	setHostLockHolder(t, true, 42)
	connection, err := FindHost(dir)
	if err != nil || connection == nil {
		t.Fatalf("FindHost = %+v, %v", connection, err)
	}
	return dir, connection
}

func TestFindHostIgnoresAStateWhoseHostIsGone(t *testing.T) {
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) { return nil, errors.New("unused") })
	dir, _ := publishFixture(t, fixture)
	for name, holder := range map[string]struct {
		held bool
		pid  int
	}{"no host": {false, 0}, "another host": {true, 43}} {
		setHostLockHolder(t, holder.held, holder.pid)
		if c, err := FindHost(dir); c != nil || err != nil {
			t.Errorf("%s: FindHost = %+v, %v; the key could reach another process", name, c, err)
		}
	}
	setHostLockHolder(t, true, 42)
	if err := os.Remove(filepath.Join(dir, HostStateFileName)); err != nil {
		t.Fatal(err)
	}
	if c, err := FindHost(dir); c != nil || err != nil {
		t.Errorf("a host still starting: FindHost = %+v, %v", c, err)
	}
}

func TestHostControlRoutesNeedTheirOwnToken(t *testing.T) {
	engine := newFakeEngine(t)
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) { return engine.running(), nil })
	stopped := make(chan struct{})
	fixture.host.cfg.Shutdown = func() { close(stopped) }
	control := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testControlToken) }
	for _, tc := range []struct {
		name, method, path string
		edit               func(*http.Request)
		want               int
	}{
		{"api key reads status", "GET", "/citadel/status", nil, 401},
		{"api key stops the host", "POST", "/citadel/shutdown", nil, 401},
		{"no token", "POST", "/citadel/unload", func(r *http.Request) { r.Header.Del("Authorization") }, 401},
		{"control token on a model route", "GET", "/v1/models", control, 401},
		{"browser with the token", "GET", "/citadel/status", func(r *http.Request) {
			control(r)
			r.Header.Set("Origin", "https://evil.example")
		}, 403},
		{"rebound host with the token", "GET", "/citadel/status", func(r *http.Request) {
			control(r)
			r.Host = "evil.example"
		}, 403},
		{"wrong method", "GET", "/citadel/shutdown", control, 404},
		{"unknown action", "POST", "/citadel/exec", control, 404},
	} {
		if response, body := fixture.do(t, tc.method, tc.path, "", tc.edit); response.StatusCode != tc.want {
			t.Errorf("%s: status %d (%s), want %d", tc.name, response.StatusCode, body, tc.want)
		}
	}
	if fixture.launches.Load() != 0 {
		t.Fatal("a refused control request loaded the model")
	}

	_, connection := publishFixture(t, fixture)
	if err := connection.WaitReady(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if status, err := connection.Unload(t.Context()); err != nil || status.State != HostUnloaded {
		t.Fatalf("Unload = %+v, %v", status, err)
	}
	if status, err := connection.Status(t.Context()); err != nil || status.Model != "fixture-model" {
		t.Fatalf("Status = %+v, %v", status, err)
	}
	if _, err := connection.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown was not requested")
	}
	if status, err := connection.Load(t.Context()); err != nil || status.State != HostUnloaded {
		t.Fatalf("a stopped host loaded again: %+v, %v", status, err)
	}
}

func TestHostWithoutAControlTokenHasNoControlRoutes(t *testing.T) {
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) { return nil, errors.New("unused") })
	fixture.host.cfg.ControlToken = ""
	response, _ := fixture.do(t, "GET", "/citadel/status", "", func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") })
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", response.StatusCode)
	}
	if _, err := NewHost(HostConfig{Alias: "m", Key: testHostKey, ControlToken: testHostKey,
		Launch: fixture.host.cfg.Launch}); err == nil {
		t.Fatal("accepted one credential for both surfaces")
	}
}

func TestWaitReadyExplainsAFailureWithoutRetrying(t *testing.T) {
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		return nil, &EngineLaunchError{Err: errors.New("exit status 1"), Log: "unable to allocate CUDA0 buffer"}
	})
	_, connection := publishFixture(t, fixture)
	fixture.host.Load()
	waitHostState(t, fixture.host, HostFailed)
	if err := connection.WaitReady(t.Context(), nil); err == nil || !strings.Contains(err.Error(), "Not enough memory") {
		t.Fatalf("WaitReady = %v", err)
	}
	if got := fixture.launches.Load(); got != 1 {
		t.Fatalf("launches = %d", got)
	}
}

func TestHostReportsLoadProgress(t *testing.T) {
	engine := newFakeEngine(t)
	loading, finish := make(chan struct{}), make(chan struct{})
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) { return nil, nil })
	var stale func(int)
	fixture.host.cfg.Launch = func(_ context.Context, progress func(int)) (*RunningEngine, error) {
		stale = progress
		progress(42)
		close(loading)
		<-finish
		return engine.running(), nil
	}
	fixture.host.Load()
	<-loading
	fixture.advance(90 * time.Second)
	if status := fixture.host.Status(); status.ProgressPercent != 42 || status.LoadingSeconds != 90 {
		t.Fatalf("loading status = %+v", status)
	}
	close(finish)
	waitHostState(t, fixture.host, HostReady)
	stale(50)
	if status := fixture.host.Status(); status.ProgressPercent != 0 || status.LoadingSeconds != 0 {
		t.Fatalf("a ready model still reports a load: %+v", status)
	}
}

func TestWatchLoadProgressReadsTheEngineEvents(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models/sse" || r.Header.Get("Authorization") != "Bearer engine-key" {
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		// The shape the pinned engine sends for one status_change event.
		fmt.Fprint(w, `data: {"model":"m","event":"status_change","data":{"status":"loading","progress":{"stages":["text_model"],"current":"text_model","value":0.42}}}`+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	got := make(chan int, 1)
	go watchLoadProgress(ctx, server.Listener.Addr().(*net.TCPAddr).Port, "engine-key", func(percent int) {
		select {
		case got <- percent:
		default:
		}
	})
	select {
	case percent := <-got:
		if percent != 42 {
			t.Fatalf("progress = %d", percent)
		}
	case <-ctx.Done():
		t.Fatal("no progress reported")
	}
}
