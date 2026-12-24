package modelhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// instantClock makes restart delays immediate but keeps real time otherwise.
type instantClock struct{}

func (instantClock) Now() time.Time { return time.Now() }
func (instantClock) After(d time.Duration) <-chan time.Time {
	if d >= 20*time.Second { // the stop grace, not a restart delay
		return time.After(d)
	}
	ch := make(chan time.Time, 1)
	ch <- time.Now()
	return ch
}

// fakeEngine is an EngineFunc whose behaviour each test scripts.
type fakeEngine struct {
	starts  atomic.Int32
	running atomic.Int32
	overlap atomic.Bool
	handler http.Handler
	// ready gates readiness; nil means ready at once.
	ready chan struct{}
	// crash ends the running engine with an error.
	crash chan struct{}
	// fail makes a start fail during load after writing this log line.
	fail string
}

func (f *fakeEngine) run(ctx context.Context, port int, output io.Writer, ready func() error) error {
	f.starts.Add(1)
	if f.running.Add(1) > 1 {
		f.overlap.Store(true)
	}
	defer f.running.Add(-1)
	if f.fail != "" {
		fmt.Fprintln(output, f.fail)
		return errors.New("exit status 1")
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return err
	}
	server := &http.Server{Handler: f.handler}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	if f.ready != nil {
		select {
		case <-f.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := ready(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return nil
	case <-f.crash:
		return errors.New("exit status 3")
	}
}

func newTestHost(t *testing.T, engine *fakeEngine) *Host {
	t.Helper()
	if engine.handler == nil {
		engine.handler = http.NotFoundHandler()
	}
	h := New(Config{Model: "example-model", Engine: engine.run, EngineKey: "engine-key"})
	h.clock = instantClock{}
	t.Cleanup(h.close)
	return h
}

func waitState(t *testing.T, h *Host, want State) Status {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := h.Status()
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("state = %+v, want %s", st, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestHostRestartsACrashedEngine(t *testing.T) {
	engine := &fakeEngine{crash: make(chan struct{})}
	h := newTestHost(t, engine)
	h.Load()
	waitState(t, h, StateReady)
	engine.crash <- struct{}{}
	deadline := time.Now().Add(10 * time.Second)
	for engine.starts.Load() != 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	waitState(t, h, StateReady)
	if engine.starts.Load() != 2 || engine.overlap.Load() {
		t.Fatalf("starts = %d, overlap = %v", engine.starts.Load(), engine.overlap.Load())
	}
}

func TestHostStopsAfterRepeatedCrashesAndLoadTriesAgain(t *testing.T) {
	engine := &fakeEngine{fail: "error loading model: bad magic"}
	h := newTestHost(t, engine)
	h.Load()
	if st := waitState(t, h, StateFailed); st.Reason != ReasonEngineStopped {
		t.Fatalf("reason = %q", st.Reason)
	}
	if got := engine.starts.Load(); got != maxCrashes {
		t.Fatalf("starts = %d, want %d", got, maxCrashes)
	}
	// A request never retries a failed model on its own.
	if _, _, st, ok := h.begin(); ok || st.State != StateFailed {
		t.Fatalf("request on a failed model = %+v, %v", st, ok)
	}
	h.mu.Lock()
	done := h.lastDone
	h.mu.Unlock()
	<-done
	h.Load()
	waitState(t, h, StateFailed)
	if got := engine.starts.Load(); got <= maxCrashes {
		t.Fatalf("an explicit load did not try again (starts = %d)", got)
	}
}

func TestHostNeverRetriesOutOfMemory(t *testing.T) {
	for _, line := range []string{
		"llama_model_load: error loading model: unable to allocate CUDA0 buffer",
		"ggml_vulkan: Device memory allocation failed: ErrorOutOfDeviceMemory",
		"alloc_tensor_range: failed to allocate CPU buffer of size 1",
	} {
		engine := &fakeEngine{fail: line}
		h := newTestHost(t, engine)
		h.Load()
		if st := waitState(t, h, StateFailed); st.Reason != ReasonOutOfMemory {
			t.Fatalf("%q: reason = %q", line, st.Reason)
		}
		if got := engine.starts.Load(); got != 1 {
			t.Fatalf("%q: started %d times", line, got)
		}
	}
}

func TestHostIdleUnloadFreesTheEngineAndTheNextRequestReloads(t *testing.T) {
	engine := &fakeEngine{}
	h := newTestHost(t, engine)
	h.cfg.IdleTimeout = time.Hour
	var offset atomic.Int64
	h.now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }

	h.Load()
	waitState(t, h, StateReady)
	_, end, _, ok := h.begin()
	if !ok {
		t.Fatal("ready model refused a request")
	}
	offset.Store(int64(2 * time.Hour))
	h.applyIdle()
	if st := h.Status(); st.State != StateReady {
		t.Fatalf("unloaded under a running request: %+v", st)
	}
	end()
	h.applyIdle()
	if st := h.Status(); st.State != StateReady {
		t.Fatalf("the idle time must count from the end of the last request: %+v", st)
	}
	offset.Store(int64(4 * time.Hour))
	if exit := h.applyIdle(); exit {
		t.Fatal("an idle host must stay so the next request can reload")
	}
	if st := h.Status(); st.State != StateUnloaded {
		t.Fatalf("idle model still %+v", st)
	}
	h.mu.Lock()
	done := h.lastDone
	h.mu.Unlock()
	<-done
	if engine.running.Load() != 0 {
		t.Fatal("engine still running after the idle unload")
	}
	if _, _, st, ok := h.begin(); ok || st.State != StateLoading {
		t.Fatalf("request after unload = %+v, %v", st, ok)
	}
	waitState(t, h, StateReady)
}

func TestHostUnloadThenLoadNeverOverlapsEngines(t *testing.T) {
	engine := &fakeEngine{}
	h := newTestHost(t, engine)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				h.Load()
			} else {
				h.Unload()
			}
		}()
	}
	wg.Wait()
	h.Load()
	waitState(t, h, StateReady)
	if engine.overlap.Load() {
		t.Fatal("two engines ran at once")
	}
}

func TestHostRunStopsTheEngineOnShutdown(t *testing.T) {
	engine := &fakeEngine{}
	h := newTestHost(t, engine)
	ctx, stop := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() { h.Run(ctx); close(finished) }()
	h.Load()
	waitState(t, h, StateReady)
	stop()
	<-finished
	if engine.running.Load() != 0 {
		t.Fatal("the engine outlived the host")
	}
	h.Load()
	if st := h.Status(); st.State != StateUnloaded {
		t.Fatalf("a stopped host loaded again: %+v", st)
	}
}

func TestHostRunExitsWhenAFailedModelGoesUnused(t *testing.T) {
	h := newTestHost(t, &fakeEngine{fail: "out of memory"})
	h.cfg.IdleTimeout = 20 * time.Millisecond
	h.Load()
	finished := make(chan struct{})
	go func() { h.Run(context.Background()); close(finished) }()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("a failed, unused host never exited")
	}
}

func TestHostReportsLoadProgress(t *testing.T) {
	engine := &fakeEngine{ready: make(chan struct{})}
	engine.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models/sse" || r.Header.Get("Authorization") != "Bearer engine-key" {
			http.Error(w, "refused", http.StatusUnauthorized)
			return
		}
		// The shape the pinned engine sends for one status_change event.
		fmt.Fprint(w, `data: {"model":"m","event":"status_change","data":{"status":"loading","progress":{"stages":["text_model"],"current":"text_model","value":0.42}}}`+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	h := newTestHost(t, engine)
	h.Load()
	deadline := time.Now().Add(10 * time.Second)
	for h.Status().ProgressPercent != 42 {
		if time.Now().After(deadline) {
			t.Fatalf("progress never reported: %+v", h.Status())
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(engine.ready)
	if st := waitState(t, h, StateReady); st.ProgressPercent != 0 || st.LoadingSeconds != 0 {
		t.Fatalf("a ready model still reports a load: %+v", st)
	}
}
