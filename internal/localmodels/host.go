package localmodels

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Host states reported by Host.Status.
const (
	HostUnloaded = "unloaded"
	HostLoading  = "loading"
	HostReady    = "ready"
	HostFailed   = "failed"
)

// Reasons a host stops retrying the engine.
const (
	HostReasonOutOfMemory  = "out_of_memory"
	HostReasonCrashed      = "crashed"
	HostReasonLaunchFailed = "launch_failed"
	HostReasonHeld         = "held"
)

const (
	// DefaultHostIdleTimeout unloads a model nobody has used for this long,
	// which frees GPU memory; the next request loads it again.
	DefaultHostIdleTimeout = 30 * time.Minute
	// MaxHostRequestBytes bounds one request body (images ride inline).
	MaxHostRequestBytes = 64 << 20

	defaultHostRestartLimit   = 3
	defaultHostRestartBackoff = 2 * time.Second
	defaultHostRestartReset   = 5 * time.Minute
	hostRetryAfterSeconds     = 5
)

// RunningEngine is a loaded engine process the host owns.
type RunningEngine struct {
	// Port is the engine's own loopback port.
	Port int
	// Key is the engine's own API key. It never leaves this process.
	Key string
	// Done is closed when the engine process has exited.
	Done <-chan struct{}
	// Stop ends the engine and waits for it to exit.
	Stop func()
	// Log returns a bounded tail of the engine's output.
	Log func() string
}

// EngineLaunchError is a failed load, carrying the engine output so the host
// can tell an out-of-memory load from any other failure.
type EngineLaunchError struct {
	Err error
	Log string
}

func (e *EngineLaunchError) Error() string { return e.Err.Error() }
func (e *EngineLaunchError) Unwrap() error { return e.Err }

// EngineLauncher starts the engine and returns once it serves requests. It may
// report the load progress in percent on the way.
type EngineLauncher func(ctx context.Context, progress func(percent int)) (*RunningEngine, error)

// HostConfig configures a model host.
type HostConfig struct {
	// Alias is the one model id this host serves.
	Alias string
	// Key is the bearer key callers must present.
	Key    string
	Launch EngineLauncher
	// ControlToken opens the control routes. It is not Key, which agent apps
	// hold: an app that can chat must not be able to stop the host. Empty means
	// no control routes.
	ControlToken string
	// Shutdown is what the shutdown route calls.
	Shutdown func()
	// IdleTimeout of zero means DefaultHostIdleTimeout; negative never unloads.
	IdleTimeout    time.Duration
	RestartLimit   int
	RestartBackoff time.Duration
	Now            func() time.Time
	Logf           func(format string, args ...any)
}

// HostStatus is a snapshot of the host's engine state.
type HostStatus struct {
	State    string    `json:"state"`
	Reason   string    `json:"reason,omitempty"`
	Model    string    `json:"model"`
	Restarts int       `json:"restarts"`
	Held     bool      `json:"held,omitempty"`
	LoadedAt time.Time `json:"loaded_at,omitzero"`
	LastUsed time.Time `json:"last_used,omitzero"`
	// ProgressPercent and LoadingSeconds describe a load in progress. The
	// engine does not always report a percentage.
	ProgressPercent int `json:"progress_percent,omitempty"`
	LoadingSeconds  int `json:"loading_seconds,omitempty"`
}

// Host owns one engine on behalf of one OS user and serves the stable
// authenticated loopback endpoint in front of it. It loads the engine on
// demand, restarts it after a crash (but never after an out-of-memory
// failure), and unloads it when idle.
type Host struct {
	cfg       HostConfig
	transport *http.Transport
	controlMu sync.Mutex

	mu          sync.Mutex
	closed      bool
	held        bool
	allowedHost string
	state       string
	reason      string
	gen         uint64
	cancelLoad  context.CancelFunc
	loadDone    <-chan struct{}
	engine      *RunningEngine
	inflight    int
	restarts    int
	loadedAt    time.Time
	lastUsed    time.Time
	loadStart   time.Time
	progress    int
}

// NewHost validates cfg and returns an unloaded host.
func NewHost(cfg HostConfig) (*Host, error) {
	if !ValidModelAlias(cfg.Alias) || len(cfg.Key) < 32 || cfg.Launch == nil ||
		(cfg.ControlToken != "" && (len(cfg.ControlToken) < 32 || cfg.ControlToken == cfg.Key)) {
		return nil, fmt.Errorf("invalid model host settings")
	}
	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = DefaultHostIdleTimeout
	}
	if cfg.RestartLimit <= 0 {
		cfg.RestartLimit = defaultHostRestartLimit
	}
	if cfg.RestartBackoff <= 0 {
		cfg.RestartBackoff = defaultHostRestartBackoff
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Host{
		cfg: cfg,
		// Proxy nil: the engine is on loopback and no proxy setting may
		// carry the engine key anywhere else.
		transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 4},
		state:     HostUnloaded,
	}, nil
}

// SetListenAddr fixes the only Host header the endpoint accepts. Anything
// else, such as a DNS name pointing at loopback, is refused.
func (h *Host) SetListenAddr(addr net.Addr) error {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || !tcp.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		return fmt.Errorf("model host must listen on 127.0.0.1")
	}
	h.mu.Lock()
	h.allowedHost = net.JoinHostPort("127.0.0.1", strconv.Itoa(tcp.Port))
	h.mu.Unlock()
	return nil
}

// Run checks for idleness until ctx ends, then stops the engine and refuses
// any later load.
func (h *Host) Run(ctx context.Context) {
	interval := time.Minute
	if h.cfg.IdleTimeout > 0 && h.cfg.IdleTimeout/4 < interval {
		interval = max(h.cfg.IdleTimeout/4, 10*time.Millisecond)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			h.Close()
			return
		case <-ticker.C:
			h.checkIdle()
		}
	}
}

// Status returns the current state.
func (h *Host) Status() HostStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	status := HostStatus{State: h.state, Reason: h.reason, Model: h.cfg.Alias,
		Restarts: h.restarts, LoadedAt: h.loadedAt, LastUsed: h.lastUsed, Held: h.held}
	if h.state == HostLoading {
		status.ProgressPercent = h.progress
		status.LoadingSeconds = int(h.cfg.Now().Sub(h.loadStart).Seconds())
	}
	return status
}

// Load starts loading the engine unless it is already loading or loaded.
// It also clears a failure, so it is the explicit human retry.
func (h *Host) Load() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held {
		return
	}
	if h.state == HostFailed {
		h.restarts = 0
		h.reason = ""
	}
	if h.state == HostUnloaded || h.state == HostFailed {
		h.startLoadLocked(0)
	}
}

// Close stops the engine for good. The host never loads again.
func (h *Host) Close() {
	h.mu.Lock()
	h.closed = true
	eng := h.resetLocked(HostUnloaded, "")
	h.mu.Unlock()
	if eng != nil {
		eng.Stop()
	}
}

// Unload stops the engine, or abandons a load in progress. It returns only
// after the engine and any cancelled launch have stopped.
func (h *Host) Unload() {
	h.controlMu.Lock()
	defer h.controlMu.Unlock()
	h.mu.Lock()
	reason := ""
	if h.held {
		reason = HostReasonHeld
	}
	eng := h.resetLocked(HostUnloaded, reason)
	done := h.loadDone
	h.restarts = 0
	h.mu.Unlock()
	if eng != nil {
		eng.Stop()
	}
	if done != nil {
		<-done
	}
}

// Hold frees the engine and refuses loads until ReleaseHold. It waits for an
// in-progress launch to stop before returning.
func (h *Host) Hold() {
	h.controlMu.Lock()
	defer h.controlMu.Unlock()
	h.mu.Lock()
	h.held = true
	eng := h.resetLocked(HostUnloaded, HostReasonHeld)
	done := h.loadDone
	h.restarts = 0
	h.mu.Unlock()
	if eng != nil {
		eng.Stop()
	}
	if done != nil {
		<-done
	}
}

// ReleaseHold allows the next request to load the model. It does not load it.
func (h *Host) ReleaseHold() {
	h.controlMu.Lock()
	defer h.controlMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.held = false
	if h.state == HostUnloaded && h.reason == HostReasonHeld {
		h.reason = ""
	}
}

func (h *Host) resetLocked(state, reason string) *RunningEngine {
	h.gen++
	if h.cancelLoad != nil {
		h.cancelLoad()
		h.cancelLoad = nil
	}
	eng := h.engine
	h.engine = nil
	h.state = state
	h.reason = reason
	return eng
}

func (h *Host) startLoadLocked(delay time.Duration) {
	if h.closed || h.held {
		h.state = HostUnloaded
		if h.held {
			h.reason = HostReasonHeld
		}
		return
	}
	h.gen++
	gen := h.gen
	if h.cancelLoad != nil {
		h.cancelLoad()
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	h.cancelLoad = cancel
	h.loadDone = done
	h.state = HostLoading
	h.reason = ""
	h.loadStart, h.progress = h.cfg.Now(), 0
	go func() {
		defer close(done)
		h.load(ctx, gen, delay)
	}()
}

func (h *Host) load(ctx context.Context, gen uint64, delay time.Duration) {
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	eng, err := h.cfg.Launch(ctx, func(percent int) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if gen == h.gen && h.state == HostLoading {
			h.progress = percent
		}
	})
	h.mu.Lock()
	if gen != h.gen {
		h.mu.Unlock()
		if eng != nil {
			eng.Stop()
		}
		return
	}
	if err != nil {
		var launchErr *EngineLaunchError
		output := ""
		if errors.As(err, &launchErr) {
			output = launchErr.Log
		}
		h.cfg.Logf("model engine failed to load: %v", err)
		h.engineFailedLocked(output, HostReasonLaunchFailed)
		h.mu.Unlock()
		return
	}
	now := h.cfg.Now()
	h.engine, h.state, h.reason = eng, HostReady, ""
	h.loadedAt, h.lastUsed = now, now
	h.mu.Unlock()
	go h.watch(eng, gen)
}

func (h *Host) watch(eng *RunningEngine, gen uint64) {
	<-eng.Done
	// Stop after an exit still ends any process the engine left behind and
	// releases its handles; it is safe to call twice.
	defer eng.Stop()
	h.mu.Lock()
	defer h.mu.Unlock()
	if gen != h.gen || h.engine != eng {
		return
	}
	h.engine = nil
	output := ""
	if eng.Log != nil {
		output = eng.Log()
	}
	h.cfg.Logf("model engine stopped unexpectedly")
	if h.cfg.Now().Sub(h.loadedAt) >= defaultHostRestartReset {
		h.restarts = 0
	}
	h.engineFailedLocked(output, HostReasonCrashed)
}

// engineFailedLocked decides between a restart and a terminal failure. An
// out-of-memory failure is never retried: loading the same model into the
// same memory would fail the same way.
func (h *Host) engineFailedLocked(output, reason string) {
	if EngineOutOfMemory(output) {
		h.resetLocked(HostFailed, HostReasonOutOfMemory)
		return
	}
	h.restarts++
	if h.restarts > h.cfg.RestartLimit {
		h.resetLocked(HostFailed, reason)
		return
	}
	h.startLoadLocked(h.cfg.RestartBackoff * time.Duration(1<<(h.restarts-1)))
}

func (h *Host) checkIdle() {
	if h.cfg.IdleTimeout < 0 {
		return
	}
	h.mu.Lock()
	if h.state != HostReady || h.inflight > 0 || h.cfg.Now().Sub(h.lastUsed) < h.cfg.IdleTimeout {
		h.mu.Unlock()
		return
	}
	eng := h.resetLocked(HostUnloaded, "")
	h.restarts = 0
	h.mu.Unlock()
	h.cfg.Logf("model unloaded after %s idle", h.cfg.IdleTimeout)
	if eng != nil {
		eng.Stop()
	}
}

var engineOOMMarkers = []string{
	"out of memory",
	"failed to allocate",
	"unable to allocate",
	"cudamalloc failed",
	"erroroutofdevicememory",
	"outofdevicememory",
}

// EngineOutOfMemory classifies engine output as an allocation failure.
func EngineOutOfMemory(output string) bool {
	lower := strings.ToLower(output)
	for _, marker := range engineOOMMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// ServeHTTP is the stable endpoint. It refuses browsers (any Origin or
// Fetch Metadata header), any Host other than the exact listen address, and
// any caller without the key, before it reads a body or touches the engine.
func (h *Host) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	allowedHost := h.allowedHost
	h.mu.Unlock()
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" ||
		r.Header.Get("Sec-Fetch-Mode") != "" {
		writeHostError(w, http.StatusForbidden, "browser_refused", "browser requests are not accepted")
		return
	}
	if allowedHost == "" || r.Host != allowedHost {
		writeHostError(w, http.StatusForbidden, "host_refused", "unexpected Host header")
		return
	}
	if action, ok := strings.CutPrefix(r.URL.Path, hostControlPrefix); ok {
		h.serveControl(w, r, action)
		return
	}
	if !bearerMatches(r.Header.Get("Authorization"), h.cfg.Key) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeHostError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
		return
	}
	switch {
	case r.URL.Path == "/v1/models" && r.Method == http.MethodGet:
		h.serveModels(w)
	case (r.URL.Path == "/v1/chat/completions" || r.URL.Path == "/v1/completions") &&
		r.Method == http.MethodPost:
		h.serveInference(w, r)
	default:
		writeHostError(w, http.StatusNotFound, "not_found", "unknown route")
	}
}

func bearerMatches(header, want string) bool {
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

const hostControlPrefix = "/citadel/"

// serveControl answers the user's own commands. ServeHTTP has already refused
// browsers and foreign Host headers.
func (h *Host) serveControl(w http.ResponseWriter, r *http.Request, action string) {
	if !bearerMatches(r.Header.Get("Authorization"), h.cfg.ControlToken) {
		writeHostError(w, http.StatusUnauthorized, "invalid_control_token", "missing or invalid control token")
		return
	}
	switch r.Method + " " + action {
	case "GET status":
	case "POST load":
		h.touch()
		h.Load()
	case "POST unload":
		h.Unload()
	case "POST hold":
		h.Hold()
	case "POST release":
		h.ReleaseHold()
	case "POST shutdown":
		// Stop the engine before answering, so the caller knows it is gone.
		h.Close()
		if h.cfg.Shutdown != nil {
			defer h.cfg.Shutdown()
		}
	default:
		writeHostError(w, http.StatusNotFound, "not_found", "unknown route")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(h.Status())
}

// touch counts as use, so a ready model is not unloaded for being idle just
// before the request a caller is about to send.
func (h *Host) touch() {
	h.mu.Lock()
	h.lastUsed = h.cfg.Now()
	h.mu.Unlock()
}

// serveModels answers from the host itself so listing never loads a model.
func (h *Host) serveModels(w http.ResponseWriter) {
	status := h.Status()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data": []map[string]any{{
			"id": h.cfg.Alias, "object": "model", "owned_by": "citadel-local",
			"status": status.State,
		}},
	})
}

func (h *Host) serveInference(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxHostRequestBytes+1))
	if err != nil {
		writeHostError(w, http.StatusBadRequest, "invalid_request", "could not read request")
		return
	}
	if len(body) > MaxHostRequestBytes {
		writeHostError(w, http.StatusRequestEntityTooLarge, "invalid_request", "request too large")
		return
	}
	var request struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		writeHostError(w, http.StatusBadRequest, "invalid_request", "request body must be JSON")
		return
	}
	if request.Model != "" && request.Model != h.cfg.Alias {
		writeHostError(w, http.StatusNotFound, "model_not_found", "this host serves only "+h.cfg.Alias)
		return
	}
	eng, status := h.acquire()
	if eng == nil {
		if status.Held {
			writeHostError(w, http.StatusServiceUnavailable, "model_held",
				"the GPU is reserved for another app; the model loads again once it is released")
			return
		}
		if status.State == HostFailed {
			writeHostError(w, http.StatusServiceUnavailable, "model_unavailable",
				"the model is not running: "+status.Reason)
			return
		}
		writeHostWarming(w, h.cfg.Alias)
		return
	}
	defer h.release()
	proxy := &httputil.ReverseProxy{
		Transport:     h.transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(eng.Port))
			pr.Out.Host = pr.Out.URL.Host
			// Rebuild headers from an allowlist so no caller header, and
			// never the caller's key, reaches the engine.
			header := http.Header{}
			for _, name := range []string{"Content-Type", "Accept"} {
				if value := pr.In.Header.Get(name); value != "" {
					header.Set(name, value)
				}
			}
			header.Set("Authorization", "Bearer "+eng.Key)
			pr.Out.Header = header
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			writeHostError(w, http.StatusBadGateway, "upstream_error", "the model engine did not answer")
		},
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	proxy.ServeHTTP(w, r)
}

// acquire returns the ready engine and counts the request as in flight, or
// starts a load and returns nil.
func (h *Host) acquire() (*RunningEngine, HostStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state == HostReady && h.engine != nil {
		h.inflight++
		h.lastUsed = h.cfg.Now()
		return h.engine, HostStatus{}
	}
	if h.held {
		return nil, HostStatus{State: h.state, Reason: h.reason, Held: true}
	}
	if h.state == HostUnloaded {
		h.startLoadLocked(0)
	}
	return nil, HostStatus{State: h.state, Reason: h.reason}
}

func (h *Host) release() {
	h.mu.Lock()
	h.inflight--
	h.lastUsed = h.cfg.Now()
	h.mu.Unlock()
}

func writeHostWarming(w http.ResponseWriter, model string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", strconv.Itoa(hostRetryAfterSeconds))
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"message": fmt.Sprintf("model %q is loading", model),
			"type":    "model_warming",
		},
		"status":      "model_warming",
		"model":       model,
		"eta_seconds": 0,
		"retry_after": hostRetryAfterSeconds,
	})
}

func writeHostError(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": message, "type": kind},
	})
}
