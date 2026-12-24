package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testHostKey    = "0123456789abcdef0123456789abcdef"
	testControlKey = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

// fakeEngine is an in-process engine: an httptest server that checks the
// engine key and records what reached it.
type fakeEngine struct {
	server *httptest.Server
	done   chan struct{}
	once   sync.Once
	log    string

	mu      sync.Mutex
	headers []http.Header
}

func newFakeEngine(t *testing.T) *fakeEngine {
	t.Helper()
	engine := &fakeEngine{done: make(chan struct{})}
	engine.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		engine.mu.Lock()
		engine.headers = append(engine.headers, r.Header.Clone())
		engine.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer engine-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hello"}}]}`)
	}))
	t.Cleanup(engine.server.Close)
	return engine
}

func (e *fakeEngine) crash() { e.once.Do(func() { close(e.done) }) }

func (e *fakeEngine) running() *RunningEngine {
	port := e.server.Listener.Addr().(*net.TCPAddr).Port
	return &RunningEngine{Port: port, Key: "engine-key", Done: e.done, Stop: e.crash,
		Log: func() string { return e.log }}
}

type hostFixture struct {
	host     *Host
	addr     string
	launches atomic.Int32
	now      atomic.Pointer[time.Time]
}

func newHostFixture(t *testing.T, launch func(n int32) (*RunningEngine, error)) *hostFixture {
	t.Helper()
	fixture := &hostFixture{}
	start := time.Unix(1_700_000_000, 0)
	fixture.now.Store(&start)
	host, err := NewHost(HostConfig{
		Alias:      "fixture-model",
		Key:        testHostKey,
		ControlKey: testControlKey,
		Launch: func(context.Context) (*RunningEngine, error) {
			return launch(fixture.launches.Add(1))
		},
		RestartBackoff: time.Millisecond,
		Now:            func() time.Time { return *fixture.now.Load() },
	})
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
	server := httptest.NewUnstartedServer(host)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	t.Cleanup(host.Close)
	fixture.host = host
	fixture.addr = listener.Addr().String()
	return fixture
}

func (f *hostFixture) advance(d time.Duration) {
	next := f.now.Load().Add(d)
	f.now.Store(&next)
}

func (f *hostFixture) do(t *testing.T, method, path, body string, edit func(*http.Request)) (*http.Response, string) {
	t.Helper()
	request, err := http.NewRequest(method, "http://"+f.addr+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+testHostKey)
	request.Header.Set("Content-Type", "application/json")
	if edit != nil {
		edit(request)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(response.Body)
	response.Body.Close()
	return response, string(data)
}

func waitHostState(t *testing.T, host *Host, want string) HostStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status := host.Status()
		if status.State == want {
			return status
		}
		if time.Now().After(deadline) {
			t.Fatalf("host state = %+v, want %s", status, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

const chatBody = `{"model":"fixture-model","messages":[{"role":"user","content":"hi"}]}`

func TestHostRefusesBrowsersWrongHostAndMissingKeyBeforeLoading(t *testing.T) {
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		return nil, errors.New("must not launch")
	})
	cases := map[string]func(*http.Request){
		"origin":         func(r *http.Request) { r.Header.Set("Origin", "https://example.test") },
		"null origin":    func(r *http.Request) { r.Header.Set("Origin", "null") },
		"fetch metadata": func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		"rebinding host": func(r *http.Request) { r.Host = "attacker.example:" + strings.Split(fixture.addr, ":")[1] },
		"localhost name": func(r *http.Request) { r.Host = "localhost:" + strings.Split(fixture.addr, ":")[1] },
		"no key":         func(r *http.Request) { r.Header.Del("Authorization") },
		"wrong key":      func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+strings.Repeat("0", 32)) },
	}
	for name, edit := range cases {
		response, _ := fixture.do(t, http.MethodPost, "/v1/chat/completions", chatBody, edit)
		if response.StatusCode != http.StatusForbidden && response.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want refusal", name, response.StatusCode)
		}
	}
	if fixture.launches.Load() != 0 || fixture.host.Status().State != HostUnloaded {
		t.Fatalf("a refused request started the engine: %+v", fixture.host.Status())
	}
}

func TestHostModelsListsAliasWithoutLoading(t *testing.T) {
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		return nil, errors.New("must not launch")
	})
	response, body := fixture.do(t, http.MethodGet, "/v1/models", "", nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", response.StatusCode)
	}
	var listing struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &listing); err != nil {
		t.Fatal(err)
	}
	if len(listing.Data) != 1 || listing.Data[0].ID != "fixture-model" || listing.Data[0].Status != HostUnloaded {
		t.Fatalf("models = %s", body)
	}
	if fixture.launches.Load() != 0 {
		t.Fatal("listing models loaded the engine")
	}
}

func TestHostLoadsOnDemandThenProxiesWithEngineKeyOnly(t *testing.T) {
	engine := newFakeEngine(t)
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) { return engine.running(), nil })
	response, body := fixture.do(t, http.MethodPost, "/v1/chat/completions", chatBody, nil)
	if response.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, `"model_warming"`) ||
		response.Header.Get("Retry-After") == "" {
		t.Fatalf("first request = %d %s, want model_warming", response.StatusCode, body)
	}
	waitHostState(t, fixture.host, HostReady)
	response, body = fixture.do(t, http.MethodPost, "/v1/chat/completions", chatBody, func(r *http.Request) {
		r.Header.Set("Cookie", "session=secret")
		r.Header.Set("X-Forwarded-For", "203.0.113.1")
	})
	if response.StatusCode != http.StatusOK || !strings.Contains(body, "hello") {
		t.Fatalf("proxied request = %d %s", response.StatusCode, body)
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	last := engine.headers[len(engine.headers)-1]
	if last.Get("Authorization") != "Bearer engine-key" || last.Get("Cookie") != "" ||
		strings.Contains(last.Get("X-Forwarded-For"), "203.0.113.1") {
		t.Fatalf("engine saw caller headers: %v", last)
	}
	for _, values := range last {
		for _, value := range values {
			if strings.Contains(value, testHostKey) {
				t.Fatal("host key reached the engine")
			}
		}
	}
}

func TestHostRefusesOtherModelNames(t *testing.T) {
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		return nil, errors.New("must not launch")
	})
	response, body := fixture.do(t, http.MethodPost, "/v1/chat/completions",
		`{"model":"other","messages":[]}`, nil)
	if response.StatusCode != http.StatusNotFound || !strings.Contains(body, "model_not_found") {
		t.Fatalf("status = %d %s", response.StatusCode, body)
	}
}

func TestHostOutOfMemoryIsNotRetried(t *testing.T) {
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		return nil, &EngineLaunchError{Err: errors.New("exited"),
			Log: "ggml_backend_cuda_buffer_type_alloc_buffer: allocating 20000 MiB on device 0: cudaMalloc failed: out of memory"}
	})
	fixture.host.Load()
	status := waitHostState(t, fixture.host, HostFailed)
	if status.Reason != HostReasonOutOfMemory {
		t.Fatalf("reason = %q", status.Reason)
	}
	time.Sleep(20 * time.Millisecond)
	if n := fixture.launches.Load(); n != 1 {
		t.Fatalf("launches = %d, want 1", n)
	}
	response, body := fixture.do(t, http.MethodPost, "/v1/chat/completions", chatBody, nil)
	if response.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "model_unavailable") {
		t.Fatalf("request after OOM = %d %s", response.StatusCode, body)
	}
	if n := fixture.launches.Load(); n != 1 {
		t.Fatalf("a request retried an out-of-memory load: launches = %d", n)
	}
}

func TestHostRestartsCrashedEngineUpToLimit(t *testing.T) {
	engines := []*fakeEngine{}
	var mu sync.Mutex
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		engine := newFakeEngine(t)
		mu.Lock()
		engines = append(engines, engine)
		mu.Unlock()
		return engine.running(), nil
	})
	fixture.host.Load()
	waitHostState(t, fixture.host, HostReady)
	for i := 0; i < defaultHostRestartLimit; i++ {
		mu.Lock()
		current := engines[len(engines)-1]
		mu.Unlock()
		current.crash()
		deadline := time.Now().Add(5 * time.Second)
		for fixture.launches.Load() != int32(i+2) || fixture.host.Status().State != HostReady {
			if time.Now().After(deadline) {
				t.Fatalf("crash %d not restarted: %+v", i+1, fixture.host.Status())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	mu.Lock()
	last := engines[len(engines)-1]
	mu.Unlock()
	last.crash()
	status := waitHostState(t, fixture.host, HostFailed)
	if status.Reason != HostReasonCrashed {
		t.Fatalf("reason = %q", status.Reason)
	}
	fixture.host.Load()
	waitHostState(t, fixture.host, HostReady)
}

func TestHostUnloadsWhenIdleButNotWithRequestInFlight(t *testing.T) {
	engine := newFakeEngine(t)
	stopped := atomic.Bool{}
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		running := engine.running()
		running.Stop = func() { stopped.Store(true); engine.crash() }
		return running, nil
	})
	fixture.host.Load()
	waitHostState(t, fixture.host, HostReady)
	fixture.advance(DefaultHostIdleTimeout - time.Second)
	fixture.host.checkIdle()
	if fixture.host.Status().State != HostReady {
		t.Fatal("unloaded before the idle timeout")
	}
	if eng, _ := fixture.host.acquire(); eng == nil {
		t.Fatal("acquire failed")
	}
	fixture.advance(2 * DefaultHostIdleTimeout)
	fixture.host.checkIdle()
	if fixture.host.Status().State != HostReady || stopped.Load() {
		t.Fatal("unloaded with a request in flight")
	}
	fixture.host.release()
	fixture.advance(DefaultHostIdleTimeout)
	fixture.host.checkIdle()
	if fixture.host.Status().State != HostUnloaded || !stopped.Load() {
		t.Fatalf("idle engine not unloaded: %+v", fixture.host.Status())
	}
	time.Sleep(20 * time.Millisecond)
	if fixture.host.Status().State != HostUnloaded {
		t.Fatal("an idle unload was treated as a crash and restarted")
	}
}

func TestHostCloseRefusesLaterLoads(t *testing.T) {
	fixture := newHostFixture(t, func(int32) (*RunningEngine, error) {
		return nil, errors.New("must not launch")
	})
	fixture.host.Close()
	fixture.host.Load()
	time.Sleep(20 * time.Millisecond)
	if fixture.launches.Load() != 0 {
		t.Fatal("closed host loaded the engine")
	}
}

func TestEngineOutOfMemoryClassification(t *testing.T) {
	for _, line := range []string{
		"cudaMalloc failed: out of memory",
		"ggml_vulkan: Device memory allocation failed: ErrorOutOfDeviceMemory",
		"llama_model_load: error loading model: failed to allocate buffer",
	} {
		if !EngineOutOfMemory(line) {
			t.Errorf("not classified as out of memory: %q", line)
		}
	}
	if EngineOutOfMemory("error: invalid magic number in GGUF file") {
		t.Error("ordinary load failure classified as out of memory")
	}
}

func TestSetListenAddrRequiresIPv4Loopback(t *testing.T) {
	host, err := NewHost(HostConfig{Alias: "m", Key: testHostKey,
		Launch: func(context.Context) (*RunningEngine, error) { return nil, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := host.SetListenAddr(&net.TCPAddr{IP: net.IPv4zero, Port: 8080}); err == nil {
		t.Fatal("wildcard listen address accepted")
	}
}

func TestModelAliasForFileDropsPathAndShardSuffix(t *testing.T) {
	cases := map[string]string{
		`C:\Users\someone\models\Qwen4-35B-A3B-UD-Q4_K_M-00001-of-00002.gguf`: "Qwen4-35B-A3B-UD-Q4_K_M",
		"/home/someone/model.Q4_K_M.GGUF":                                     "model.Q4_K_M",
	}
	for path, want := range cases {
		got, err := ModelAliasForFile(path)
		if err != nil || got != want {
			t.Errorf("ModelAliasForFile(%q) = %q, %v; want %q", path, got, err, want)
		}
	}
	if _, err := ModelAliasForFile(`C:\models\has space.gguf`); err == nil {
		t.Error("alias with a space accepted")
	}
}

func TestHostStateRoundTripAndKeyIsStable(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	key, keyPath, err := EnsureHostKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	again, _, err := EnsureHostKey(dir)
	if err != nil || again != key {
		t.Fatalf("key not stable: %v", err)
	}
	if got, err := ReadHostKey(keyPath); err != nil || got != key {
		t.Fatalf("ReadHostKey = %q, %v", got, err)
	}
	state := HostState{Version: 1, PID: os.Getpid(), Port: 41000, Model: "fixture-model", KeyFile: keyPath}
	if err := WriteHostState(dir, state); err != nil {
		t.Fatal(err)
	}
	got, err := ReadHostState(dir)
	if err != nil || got != state {
		t.Fatalf("ReadHostState = %+v, %v", got, err)
	}
	if got.Endpoint() != "http://127.0.0.1:41000/v1" {
		t.Fatalf("endpoint = %s", got.Endpoint())
	}
	data, _ := os.ReadFile(filepath.Join(dir, HostStateFileName))
	if strings.Contains(string(data), key) {
		t.Fatal("state file carries the key")
	}
	if err := WriteHostState(dir, HostState{Version: 1, PID: 1, Port: 1, Model: "a b", KeyFile: keyPath}); err == nil {
		t.Fatal("invalid model name accepted")
	}
}
