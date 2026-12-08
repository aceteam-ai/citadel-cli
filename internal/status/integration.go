package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// IntegrationHealthSchema is the schema marker carried by an
// integration-health/1 body. It is deliberately identical to the wire type the
// bridge modules expose on GET /integration/health so the node can report the
// bridge's own body plus the heartbeat-only self-heal counters without
// translating most fields.
const IntegrationHealthSchema = "integration-health/1"

const (
	IntegrationProcessUp      = "up"
	IntegrationProcessDown    = "down"
	IntegrationProcessUnknown = "unknown"

	IntegrationUpstreamLoggedIn  = "logged_in"
	IntegrationUpstreamLoggedOut = "logged_out"
	IntegrationUpstreamUnknown   = "unknown"

	IntegrationNeedsHumanQR           = "qr"
	IntegrationNeedsHumanConfirm      = "confirm"
	IntegrationNeedsHumanSecondFactor = "second_factor"

	IntegrationDetailProbeTimeout       = "probe_timeout"
	IntegrationDetailBridgeUnreachable  = "bridge_unreachable"
	IntegrationDetailProbeHTTP5xx       = "probe_http_5xx"
	IntegrationDetailProbeHTTP4xx       = "probe_http_4xx"
	IntegrationDetailProbeHTTP3xx       = "probe_http_3xx"
	IntegrationDetailProbeBadBody       = "probe_bad_body"
	IntegrationDetailBridgeNotConnected = "bridge_not_connected"
	IntegrationDetailWCFConnectFailed   = "wcf_connect_failed"
	IntegrationDetailHostSessionMissing = "host_session_missing"
)

// integrationDetailCodes is the closed enum accepted on the wire. A bridge body
// carrying any other value has that field dropped rather than forwarded to the
// backend, so a broken/hostile bridge cannot inject arbitrary metadata.
var integrationDetailCodes = map[string]struct{}{
	IntegrationDetailProbeTimeout:       {},
	IntegrationDetailBridgeUnreachable:  {},
	IntegrationDetailProbeHTTP5xx:       {},
	IntegrationDetailProbeHTTP4xx:       {},
	IntegrationDetailProbeHTTP3xx:       {},
	IntegrationDetailProbeBadBody:       {},
	IntegrationDetailBridgeNotConnected: {},
	IntegrationDetailWCFConnectFailed:   {},
	IntegrationDetailHostSessionMissing: {},
}

// integrationNeedsHumanKinds is the closed enum of needs_human.kind values.
var integrationNeedsHumanKinds = map[string]struct{}{
	IntegrationNeedsHumanQR:           {},
	IntegrationNeedsHumanConfirm:      {},
	IntegrationNeedsHumanSecondFactor: {},
}

// integrationMaxAccountRefLen caps the opaque account reference. It is supplied
// by the provisioner, but a bad value must not inflate every heartbeat.
const integrationMaxAccountRefLen = 64

// integrationMaxMetadataLen caps free-form metadata (detail_code and
// bridge_version) at 64 bytes. The fields are producer-controlled, so a broken
// or hostile bridge must not be able to inflate every heartbeat.
const integrationMaxMetadataLen = 64

// IntegrationNeedsHuman is the metadata-only "a human must act" signal on an
// integration. It never carries the QR payload, a code, or contact data.
type IntegrationNeedsHuman struct {
	Kind      string     `json:"kind"`
	Prepared  bool       `json:"prepared"`
	ExpiresAt *time.Time `json:"expires_at"`
}

// IntegrationHealth is the heartbeat-facing health of one declared integration.
// The first ten fields are the integration-health/1 wire body; the monitor may
// pass a bridge's own body through unchanged. RestartCount/LastRestartAt are
// additive, node-owned self-heal facts (omitted until this node restarts the
// bridge), so they cannot collide with a bridge body.
type IntegrationHealth struct {
	Schema        string                 `json:"schema"`
	Integration   string                 `json:"integration"`
	AccountRef    string                 `json:"account_ref"`
	ObservedAt    time.Time              `json:"observed_at"`
	Process       string                 `json:"process"`
	Upstream      string                 `json:"upstream"`
	NeedsHuman    *IntegrationNeedsHuman `json:"needs_human"`
	LastEventAt   *time.Time             `json:"last_event_at"`
	BridgeVersion string                 `json:"bridge_version"`
	DetailCode    string                 `json:"detail_code"`
	RestartCount  int                    `json:"restart_count,omitempty"`
	LastRestartAt *time.Time             `json:"last_restart_at,omitempty"`
}

// IntegrationRuntimeState is the managed bridge's runtime state as seen by the
// container runtime plus the operator's recorded intent. The zero value is
// unknown so a check that forgets to set a result can never read as a stop.
type IntegrationRuntimeState int

const (
	// IntegrationRuntimeUnknown means the runtime could not be checked (a
	// compose ps/inspect error or timeout). It is reported as process "unknown"
	// and never restarts the bridge.
	IntegrationRuntimeUnknown IntegrationRuntimeState = iota
	// IntegrationRuntimeRunning means the bridge container is up.
	IntegrationRuntimeRunning
	// IntegrationRuntimeStopped means the operator stopped the bridge (a
	// recorded desired_status: stopped, or an explicit down that removed the
	// container). Self-heal leaves it down.
	IntegrationRuntimeStopped
	// IntegrationRuntimeCrashed means the container exited, or never got past
	// created, with no operator stop recorded. Self-heal restarts it within the cap.
	IntegrationRuntimeCrashed
)

// IntegrationDeclaration describes one integration this node should probe. The
// declaration is supplied by cmd on every pass, so a newly provisioned bridge
// or a rotated tenant key is picked up without restarting the worker.
type IntegrationDeclaration struct {
	// Integration is the bridge kind reported on the wire ("whatsapp", later
	// "wechat" or any catalog bridge).
	Integration string
	// AccountRef is an opaque account identifier. It must never be a phone
	// number, wxid, or other upstream identity.
	AccountRef string
	// BaseURL is the bridge's loopback base URL, e.g. http://127.0.0.1:8081.
	BaseURL string
	// APIKey is the per-tenant data-plane key for the legacy /health endpoint.
	// It is only sent to the loopback bridge.
	APIKey string
	// BridgeVersion is the locally-known version, used when the bridge body does
	// not report one.
	BridgeVersion string
	// Managed means Citadel owns this bridge and may restart it (within the
	// self-heal cap). An externally managed bridge is never restarted.
	Managed bool
	// Runtime reports the managed bridge's runtime state and whether the
	// operator still wants it running. The monitor evaluates it inside a probe
	// pass (never on the synchronous Collect path) with a context derived from
	// the pass, so shutdown does not wait on a slow container runtime.
	// IntegrationRuntimeStopped (an operator stop) makes the bridge unmanaged, so
	// an explicit stop is never undone by self-heal. IntegrationRuntimeCrashed
	// stays managed and is restarted within the self-heal cap. A runtime-check
	// error must be reported as IntegrationRuntimeUnknown, never as stopped. Nil
	// means "no local runtime check" (unit tests, external bridges) and leaves
	// Managed unchanged.
	Runtime func(ctx context.Context) IntegrationRuntimeState
	// Restart restarts the managed bridge. Nil disables self-heal restarts.
	Restart func(ctx context.Context) error
}

// IntegrationMonitorConfig configures the per-module integration monitor.
type IntegrationMonitorConfig struct {
	// Declarations is called on every pass. It must be cheap and must return no
	// declarations when this node hosts no integration.
	Declarations func() []IntegrationDeclaration
	// Client, when set, is used instead of the monitor's own client. Tests use
	// this to point at httptest servers; production builds one client once.
	Client *http.Client
	// Now is the producer clock (defaults to time.Now).
	Now func() time.Time
	// Interval is the probe cadence (default 60s).
	Interval time.Duration
	// ProbeTimeout bounds a single HTTP probe (default 5s).
	ProbeTimeout time.Duration
	// FailThreshold is the consecutive failed-probe count that triggers a
	// restart (default 3).
	FailThreshold int
	// RestartLimit is the maximum restarts per RestartWindow (default 3/hour).
	RestartLimit int
	// RestartWindow is the sliding restart-cap window (default 1h).
	RestartWindow time.Duration
	// RestartTimeout bounds a bridge restart (default 90s).
	RestartTimeout time.Duration
	// RuntimeTimeout bounds one Runtime check (default 10s). The check also
	// inherits the probe pass's context, so cancelling the pass cancels it.
	RuntimeTimeout time.Duration
	// Log reports restarts and probe failures. Nil is a no-op.
	Log func(format string, args ...any)
}

type integrationMonitorState struct {
	failures      int
	restarts      []time.Time
	totalRestarts int
	lastRestartAt *time.Time
}

// IntegrationMonitor probes declared integrations on loopback and keeps the
// latest heartbeat block. It is safe for concurrent Snapshot/runPass use.
type IntegrationMonitor struct {
	declarations   func() []IntegrationDeclaration
	client         *http.Client
	now            func() time.Time
	interval       time.Duration
	probeTimeout   time.Duration
	failThreshold  int
	restartLimit   int
	restartWindow  time.Duration
	restartTimeout time.Duration
	runtimeTimeout time.Duration
	log            func(format string, args ...any)

	mu       sync.Mutex
	states   map[string]*integrationMonitorState
	snapshot []IntegrationHealth
	inFlight bool
}

// NewIntegrationMonitor builds a monitor with one shared HTTP client. The
// client has no proxy and does not follow redirects: both are loopback probes,
// and a redirect must be treated as a reachable response rather than chased to
// some other host.
func NewIntegrationMonitor(cfg IntegrationMonitorConfig) *IntegrationMonitor {
	interval := cfg.Interval
	if interval <= 0 {
		interval = 60 * time.Second
	}
	probeTimeout := cfg.ProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = 5 * time.Second
	}
	failThreshold := cfg.FailThreshold
	if failThreshold <= 0 {
		failThreshold = 3
	}
	restartLimit := cfg.RestartLimit
	if restartLimit <= 0 {
		restartLimit = 3
	}
	restartWindow := cfg.RestartWindow
	if restartWindow <= 0 {
		restartWindow = time.Hour
	}
	restartTimeout := cfg.RestartTimeout
	if restartTimeout <= 0 {
		restartTimeout = 90 * time.Second
	}
	runtimeTimeout := cfg.RuntimeTimeout
	if runtimeTimeout <= 0 {
		runtimeTimeout = 10 * time.Second
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	log := cfg.Log
	if log == nil {
		log = func(string, ...any) {}
	}
	client := cfg.Client
	if client == nil {
		client = newIntegrationHTTPClient(probeTimeout)
	}
	return &IntegrationMonitor{
		declarations:   cfg.Declarations,
		client:         client,
		now:            now,
		interval:       interval,
		probeTimeout:   probeTimeout,
		failThreshold:  failThreshold,
		restartLimit:   restartLimit,
		restartWindow:  restartWindow,
		restartTimeout: restartTimeout,
		runtimeTimeout: runtimeTimeout,
		log:            log,
		states:         make(map[string]*integrationMonitorState),
	}
}

// newIntegrationHTTPClient builds the single client every probe reuses. A new
// Transport per probe would leak idle connections and goroutines.
func newIntegrationHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// Start launches the monitor only when at least one integration is currently
// declared. It returns false (and starts no goroutine) on the zero-cost path.
// A later registry change is handled by cmd's onChange hook / lazy ensure.
func (m *IntegrationMonitor) Start(ctx context.Context) bool {
	if m.declaredCount() == 0 {
		return false
	}
	go m.Run(ctx)
	return true
}

// Run probes immediately and then on the configured cadence until ctx is done.
func (m *IntegrationMonitor) Run(ctx context.Context) {
	m.runPass(ctx)
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.runPass(ctx)
		}
	}
}

// RunOnce runs a single pass. It exists for tests and for a caller that wants
// to drive the cadence itself.
func (m *IntegrationMonitor) RunOnce(ctx context.Context) {
	m.runPass(ctx)
}

// Snapshot returns a copy of the latest heartbeat block, or nil before the
// first pass / when nothing is declared.
func (m *IntegrationMonitor) Snapshot() []IntegrationHealth {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.snapshot) == 0 {
		return nil
	}
	out := make([]IntegrationHealth, len(m.snapshot))
	for i, h := range m.snapshot {
		out[i] = cloneIntegrationHealth(h)
	}
	return out
}

func cloneIntegrationHealth(h IntegrationHealth) IntegrationHealth {
	if h.NeedsHuman != nil {
		n := *h.NeedsHuman
		h.NeedsHuman = &n
	}
	if h.LastEventAt != nil {
		t := *h.LastEventAt
		h.LastEventAt = &t
	}
	if h.LastRestartAt != nil {
		t := *h.LastRestartAt
		h.LastRestartAt = &t
	}
	return h
}

func (m *IntegrationMonitor) declaredCount() int {
	if m == nil || m.declarations == nil {
		return 0
	}
	return len(m.declarations())
}

func (m *IntegrationMonitor) runPass(ctx context.Context) {
	decls := m.declarations()
	if len(decls) == 0 {
		m.mu.Lock()
		m.snapshot = nil
		m.mu.Unlock()
		return
	}

	m.mu.Lock()
	if m.inFlight {
		m.mu.Unlock()
		return
	}
	m.inFlight = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.inFlight = false
		m.mu.Unlock()
	}()

	results := make([]IntegrationHealth, 0, len(decls))
	for _, d := range decls {
		// Decide whether self-heal owns the bridge inside the pass, never on the
		// synchronous Collect path. An operator stop (desired_status, or an
		// explicit down) is not "supposed to be running", so it is excluded from
		// restart. A crash exit is not an operator stop and stays managed. A
		// runtime-check error is unknown, not down.
		state := IntegrationRuntimeRunning
		if d.Managed && d.Runtime != nil {
			state = m.checkRuntime(ctx, d)
		}
		var h IntegrationHealth
		var failed bool
		switch state {
		case IntegrationRuntimeStopped:
			// Do not touch the network (and therefore do not send the tenant
			// key) for a bridge whose container is known stopped.
			d.Managed = false
			h = integrationBaseline(d, m.now(), IntegrationProcessDown, IntegrationUpstreamUnknown, "")
		case IntegrationRuntimeUnknown:
			// The runtime could not be checked, so neither the probe nor a
			// restart is justified: report unknown, distinct from down.
			d.Managed = false
			h = integrationBaseline(d, m.now(), IntegrationProcessUnknown, IntegrationUpstreamUnknown, "")
		case IntegrationRuntimeCrashed:
			// The container exited without an operator stop. Report it down
			// without a probe and count it toward the self-heal streak.
			h = integrationBaseline(d, m.now(), IntegrationProcessDown, IntegrationUpstreamUnknown, IntegrationDetailBridgeUnreachable)
			failed = true
		default:
			h, failed = m.probe(ctx, d)
		}
		h = m.selfHeal(ctx, d, h, failed)
		results = append(results, h)
	}

	m.mu.Lock()
	m.snapshot = results
	m.mu.Unlock()
}

// probe returns the integration's current health and whether this probe counts
// toward the self-heal failure streak.
func (m *IntegrationMonitor) probe(ctx context.Context, d IntegrationDeclaration) (IntegrationHealth, bool) {
	now := m.now()
	base, ok := integrationLoopbackBaseURL(d.BaseURL)
	if !ok {
		// Never send the tenant key to anything but 127.0.0.1: an invalid port or
		// a non-loopback host in a registry entry must fail closed in the probe
		// itself, not only in the cmd-side declaration.
		return integrationBaseline(d, now, IntegrationProcessUnknown, IntegrationUpstreamUnknown, IntegrationDetailBridgeUnreachable), false
	}

	statusCode, body, err := m.get(ctx, base+"/integration/health", d.APIKey)
	if err != nil {
		return m.transportOutcome(d, now, err), true
	}
	if statusCode >= 300 && statusCode < 400 {
		// The client does not follow redirects, and a redirect is not a usable
		// health answer. Treat it as unhealthy without parsing its body.
		return integrationBaseline(d, now, IntegrationProcessDown, IntegrationUpstreamUnknown, IntegrationDetailProbeHTTP3xx), true
	}
	if statusCode == http.StatusNotFound {
		// Older bridges only expose the legacy /health body. A 4xx there still
		// means the process is reachable, so it is not a transport failure.
		statusCode, body, err = m.get(ctx, base+"/health", d.APIKey)
		if err != nil {
			return m.transportOutcome(d, now, err), true
		}
		return m.legacyOutcome(d, now, statusCode, body)
	}

	if statusCode >= 500 {
		return integrationBaseline(d, now, IntegrationProcessDown, IntegrationUpstreamUnknown, IntegrationDetailProbeHTTP5xx), true
	}
	if statusCode >= 400 {
		return integrationBaseline(d, now, IntegrationProcessUp, IntegrationUpstreamUnknown, IntegrationDetailProbeHTTP4xx), false
	}
	if statusCode < 200 || statusCode >= 400 {
		return integrationBaseline(d, now, IntegrationProcessUp, IntegrationUpstreamUnknown, ""), false
	}

	var rich IntegrationHealth
	if err := json.Unmarshal(body, &rich); err != nil {
		return integrationBaseline(d, now, IntegrationProcessUp, IntegrationUpstreamUnknown, IntegrationDetailProbeBadBody), false
	}
	return m.normalizeRich(d, now, rich), false
}

// integrationLoopbackBaseURL validates a declaration's probe target before any
// request (and therefore any X-API-Key header) is built. Only the literal IPv4
// loopback 127.0.0.1 with a valid port is accepted; hostnames such as localhost
// are refused because they can resolve elsewhere.
func integrationLoopbackBaseURL(raw string) (string, bool) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		return "", false
	}
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" {
		return "", false
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", false
	}
	port := u.Port()
	if port == "" {
		return "", false
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return "", false
	}
	return u.String(), true
}

func (m *IntegrationMonitor) get(ctx context.Context, url, apiKey string) (int, []byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, m.probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func (m *IntegrationMonitor) transportOutcome(d IntegrationDeclaration, now time.Time, err error) IntegrationHealth {
	code := IntegrationDetailBridgeUnreachable
	if integrationProbeTimedOut(err) {
		code = IntegrationDetailProbeTimeout
	}
	return integrationBaseline(d, now, IntegrationProcessDown, IntegrationUpstreamUnknown, code)
}

func integrationProbeTimedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// legacyOutcome maps the pre-integration-health GET /health body. The legacy
// bridge only says connected/logged_in; connected=false is a bridge-side
// failure, while logged_in=false is a normal logged-out upstream that must
// never trigger a restart.
func (m *IntegrationMonitor) legacyOutcome(d IntegrationDeclaration, now time.Time, statusCode int, body []byte) (IntegrationHealth, bool) {
	if statusCode >= 300 && statusCode < 400 {
		return integrationBaseline(d, now, IntegrationProcessDown, IntegrationUpstreamUnknown, IntegrationDetailProbeHTTP3xx), true
	}
	if statusCode >= 500 {
		return integrationBaseline(d, now, IntegrationProcessDown, IntegrationUpstreamUnknown, IntegrationDetailProbeHTTP5xx), true
	}
	if statusCode >= 400 {
		return integrationBaseline(d, now, IntegrationProcessUp, IntegrationUpstreamUnknown, IntegrationDetailProbeHTTP4xx), false
	}
	if statusCode < 200 || statusCode >= 400 {
		return integrationBaseline(d, now, IntegrationProcessUp, IntegrationUpstreamUnknown, ""), false
	}

	var legacy struct {
		Connected *bool `json:"connected"`
		LoggedIn  *bool `json:"logged_in"`
	}
	if err := json.Unmarshal(body, &legacy); err != nil {
		return integrationBaseline(d, now, IntegrationProcessUp, IntegrationUpstreamUnknown, IntegrationDetailProbeBadBody), false
	}

	h := integrationBaseline(d, now, IntegrationProcessUp, IntegrationUpstreamUnknown, "")
	switch {
	case legacy.LoggedIn == nil:
		h.Upstream = IntegrationUpstreamUnknown
	case *legacy.LoggedIn:
		h.Upstream = IntegrationUpstreamLoggedIn
	default:
		h.Upstream = IntegrationUpstreamLoggedOut
	}

	failed := false
	switch {
	case legacy.Connected == nil:
		// A 200 response with no connected field is not a usable bridge body,
		// but the process answered so it is up.
		h.DetailCode = IntegrationDetailProbeBadBody
	case *legacy.Connected:
		h.Process = IntegrationProcessUp
	case h.Upstream == IntegrationUpstreamLoggedOut:
		// Explicitly logged out: the bridge is doing what the operator expects
		// (waiting for a scan). Never count it as a failure.
		h.Process = IntegrationProcessDown
		h.DetailCode = IntegrationDetailBridgeNotConnected
	default:
		h.Process = IntegrationProcessDown
		h.DetailCode = IntegrationDetailBridgeNotConnected
		// connected=false while logged_in is true or unknown is a bridge-side
		// failure that self-heal can repair.
		failed = true
	}
	return h, failed
}

func (m *IntegrationMonitor) normalizeRich(d IntegrationDeclaration, now time.Time, h IntegrationHealth) IntegrationHealth {
	out := integrationBaseline(d, now, h.Process, h.Upstream, h.DetailCode)
	if out.Process == "" {
		out.Process = IntegrationProcessUnknown
	}
	switch out.Process {
	case IntegrationProcessUp, IntegrationProcessDown, IntegrationProcessUnknown:
	default:
		out.Process = IntegrationProcessUnknown
	}
	switch out.Upstream {
	case IntegrationUpstreamLoggedIn, IntegrationUpstreamLoggedOut, IntegrationUpstreamUnknown:
	default:
		out.Upstream = IntegrationUpstreamUnknown
	}
	out.Schema = IntegrationHealthSchema
	out.Integration = d.Integration
	out.AccountRef = capIntegrationAccountRef(d.AccountRef)
	out.NeedsHuman = sanitizeNeedsHuman(h.NeedsHuman)
	out.LastEventAt = sanitizeIntegrationTime(h.LastEventAt)
	out.BridgeVersion = sanitizeBridgeVersion(h.BridgeVersion)
	if out.BridgeVersion == "" {
		out.BridgeVersion = sanitizeBridgeVersion(d.BridgeVersion)
	}
	out.DetailCode = sanitizeDetailCode(out.DetailCode)
	return out
}

func integrationBaseline(d IntegrationDeclaration, now time.Time, process, upstream, detailCode string) IntegrationHealth {
	if process == "" {
		process = IntegrationProcessUnknown
	}
	if upstream == "" {
		upstream = IntegrationUpstreamUnknown
	}
	return IntegrationHealth{
		Schema:        IntegrationHealthSchema,
		Integration:   d.Integration,
		AccountRef:    capIntegrationAccountRef(d.AccountRef),
		ObservedAt:    now,
		Process:       process,
		Upstream:      upstream,
		BridgeVersion: sanitizeBridgeVersion(d.BridgeVersion),
		DetailCode:    sanitizeDetailCode(detailCode),
	}
}

// selfHeal applies the accepted restart limits: restart after
// failThreshold consecutive failed probes, at most restartLimit times per
// restartWindow. Logged-out upstreams and pending human actions always reset the
// streak and never count as failures.
func (m *IntegrationMonitor) selfHeal(ctx context.Context, d IntegrationDeclaration, h IntegrationHealth, failed bool) IntegrationHealth {
	key := d.Integration + "\x00" + d.AccountRef
	now := m.now()

	m.mu.Lock()
	st := m.states[key]
	if st == nil {
		st = &integrationMonitorState{}
		m.states[key] = st
	}
	cutoff := now.Add(-m.restartWindow)
	recent := st.restarts[:0]
	for _, at := range st.restarts {
		if at.After(cutoff) || at.Equal(cutoff) {
			recent = append(recent, at)
		}
	}
	st.restarts = recent

	if !d.Managed {
		// A bridge that is not supposed to be running (an explicit stop, or one
		// whose container already exited) must not accumulate a failure streak
		// that fires immediately once it is started again.
		st.failures = 0
	} else if h.Upstream == IntegrationUpstreamLoggedOut || h.NeedsHuman != nil || !failed {
		st.failures = 0
	} else {
		st.failures++
	}

	shouldRestart := d.Managed && d.Restart != nil &&
		st.failures >= m.failThreshold && len(st.restarts) < m.restartLimit
	h.RestartCount = st.totalRestarts
	if st.lastRestartAt != nil {
		at := *st.lastRestartAt
		h.LastRestartAt = &at
	}
	m.mu.Unlock()

	if !shouldRestart {
		return h
	}

	restartErr := m.restart(ctx, d)
	// A successful compose command is not a successful self-heal if the bridge
	// container is still not running. Treat that no-op as a failure so it is
	// never reported as a restart.
	restartOK := restartErr == nil
	if restartOK && d.Runtime != nil && m.checkRuntime(ctx, d) != IntegrationRuntimeRunning {
		restartOK = false
		restartErr = fmt.Errorf("bridge container is not running after restart")
	}
	m.mu.Lock()
	// Count the attempt against the hourly cap even when it fails, so a broken
	// restart command can never hammer the bridge every pass.
	st.restarts = append(st.restarts, now)
	st.failures = 0
	if restartOK {
		st.totalRestarts++
		at := now
		st.lastRestartAt = &at
	}
	h.RestartCount = st.totalRestarts
	if st.lastRestartAt != nil {
		at := *st.lastRestartAt
		h.LastRestartAt = &at
	}
	m.mu.Unlock()

	if restartErr != nil {
		m.log("integration %s/%s self-heal restart failed: %v", d.Integration, d.AccountRef, restartErr)
	} else {
		m.log("integration %s/%s self-heal restarted bridge after %d consecutive failed probes", d.Integration, d.AccountRef, m.failThreshold)
	}
	return h
}

// checkRuntime runs the declaration's runtime check under a timeout derived from
// the caller's context, so cancelling the pass (shutdown) stops it at once.
func (m *IntegrationMonitor) checkRuntime(ctx context.Context, d IntegrationDeclaration) IntegrationRuntimeState {
	rtCtx, cancel := context.WithTimeout(ctx, m.runtimeTimeout)
	defer cancel()
	return d.Runtime(rtCtx)
}

func (m *IntegrationMonitor) restart(ctx context.Context, d IntegrationDeclaration) error {
	restartCtx, cancel := context.WithTimeout(ctx, m.restartTimeout)
	defer cancel()
	if err := d.Restart(restartCtx); err != nil {
		return fmt.Errorf("restart %s: %w", d.Integration, err)
	}
	return nil
}

func sanitizeNeedsHuman(n *IntegrationNeedsHuman) *IntegrationNeedsHuman {
	if n == nil {
		return nil
	}
	if _, ok := integrationNeedsHumanKinds[n.Kind]; !ok {
		return nil
	}
	out := *n
	if out.ExpiresAt != nil && out.ExpiresAt.IsZero() {
		out.ExpiresAt = nil
	} else {
		out.ExpiresAt = sanitizeIntegrationTime(out.ExpiresAt)
	}
	return &out
}

// sanitizeIntegrationTime normalizes a bridge-supplied timestamp to UTC and
// drops any value that still cannot be marshalled by encoding/json (for example
// a timezone offset outside RFC 3339's range) or whose year is outside 1..9999.
// A single bad timestamp must never make the whole heartbeat un-marshalable.
func sanitizeIntegrationTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	if utc.Year() < 1 || utc.Year() > 9999 {
		return nil
	}
	if _, err := json.Marshal(utc); err != nil {
		return nil
	}
	return &utc
}

// sanitizeDetailCode keeps detail_code a closed enum. Unknown values are dropped
// instead of forwarded to the backend.
func sanitizeDetailCode(s string) string {
	if _, ok := integrationDetailCodes[s]; !ok {
		return ""
	}
	return s
}

// sanitizeBridgeVersion keeps only printable ASCII characters commonly used in
// version strings (letters, digits, '.', '_', '+', '-') and caps the result at
// 64 bytes. Anything else, including control characters and ANSI escapes, is
// dropped before the value is stored or printed.
func sanitizeBridgeVersion(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < integrationMaxMetadataLen; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '+' || c == '-' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// capIntegrationAccountRef keeps account_ref to the same safe character set as
// bridge_version (letters, digits, '.', '_', '+', '-') and caps it at 64 bytes.
// The value is supposed to be an opaque tenant reference, so a control byte or
// ANSI escape from the environment/registry must never reach the heartbeat or a
// log line.
func capIntegrationAccountRef(s string) string {
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < integrationMaxAccountRefLen; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '+' || c == '-' {
			b.WriteByte(c)
		}
	}
	return b.String()
}
