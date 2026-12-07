package status

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var integrationTestNow = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func integrationTestDeclaration(baseURL string) IntegrationDeclaration {
	return IntegrationDeclaration{
		Integration: "whatsapp",
		AccountRef:  "tenant-1",
		BaseURL:     baseURL,
		APIKey:      "tenant-key",
		Managed:     true,
	}
}

func runIntegrationPass(t *testing.T, d IntegrationDeclaration, tweak func(*IntegrationMonitorConfig)) []IntegrationHealth {
	t.Helper()
	cfg := IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	m := NewIntegrationMonitor(cfg)
	m.RunOnce(context.Background())
	return m.Snapshot()
}

func TestIntegrationMonitorRichHealthy(t *testing.T) {
	now := integrationTestNow
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/integration/health" {
			t.Errorf("probed %s, want /integration/health", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(IntegrationHealth{
			Schema:        IntegrationHealthSchema,
			Integration:   "ignored",
			AccountRef:    "ignored",
			Process:       IntegrationProcessUp,
			Upstream:      IntegrationUpstreamLoggedIn,
			BridgeVersion: "2.1.0",
			LastEventAt:   &now,
		})
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.Schema != IntegrationHealthSchema || h.Integration != "whatsapp" || h.AccountRef != "tenant-1" {
		t.Errorf("identity = %+v, want schema/integration/account_ref from the declaration", h)
	}
	if h.Process != IntegrationProcessUp || h.Upstream != IntegrationUpstreamLoggedIn {
		t.Errorf("health = %s/%s, want up/logged_in", h.Process, h.Upstream)
	}
	if h.BridgeVersion != "2.1.0" {
		t.Errorf("bridge_version = %q, want 2.1.0", h.BridgeVersion)
	}
	if !h.ObservedAt.Equal(integrationTestNow) {
		t.Errorf("observed_at = %s, want producer clock %s", h.ObservedAt, integrationTestNow)
	}
	if h.LastEventAt == nil || !h.LastEventAt.Equal(now) {
		t.Errorf("last_event_at = %v, want %s", h.LastEventAt, now)
	}
}

func TestIntegrationMonitorRichLoggedOutNeedsHuman(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(IntegrationHealth{
			Schema:   IntegrationHealthSchema,
			Process:  IntegrationProcessUp,
			Upstream: IntegrationUpstreamLoggedOut,
			NeedsHuman: &IntegrationNeedsHuman{
				Kind:     IntegrationNeedsHumanQR,
				Prepared: true,
			},
		})
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.Upstream != IntegrationUpstreamLoggedOut {
		t.Errorf("upstream = %q, want logged_out", h.Upstream)
	}
	if h.NeedsHuman == nil || h.NeedsHuman.Kind != IntegrationNeedsHumanQR || !h.NeedsHuman.Prepared {
		t.Errorf("needs_human = %+v, want qr/prepared", h.NeedsHuman)
	}
}

func TestIntegrationMonitorRichMetadataLimits(t *testing.T) {
	long := strings.Repeat("x", 100)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema":         IntegrationHealthSchema,
			"process":        IntegrationProcessUp,
			"upstream":       IntegrationUpstreamLoggedIn,
			"detail_code":    long,
			"bridge_version": long,
			"needs_human": map[string]any{
				"kind":     "not-a-real-kind",
				"prepared": true,
			},
		})
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if len(h.DetailCode) > 64 || len(h.BridgeVersion) > 64 {
		t.Errorf("metadata not capped: detail=%d bridge_version=%d bytes", len(h.DetailCode), len(h.BridgeVersion))
	}
	if h.NeedsHuman != nil {
		t.Errorf("invalid needs_human kind was kept: %+v", h.NeedsHuman)
	}
}

func TestIntegrationMonitor5xx(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.Process != IntegrationProcessDown || h.DetailCode != IntegrationDetailProbeHTTP5xx {
		t.Errorf("5xx = %s/%s, want down/probe_http_5xx", h.Process, h.DetailCode)
	}
}

func TestIntegrationMonitorTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(`{"process":"up"}`))
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), func(cfg *IntegrationMonitorConfig) {
		cfg.ProbeTimeout = 20 * time.Millisecond
	})
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.Process != IntegrationProcessDown || h.DetailCode != IntegrationDetailProbeTimeout {
		t.Errorf("timeout = %s/%s, want down/probe_timeout", h.Process, h.DetailCode)
	}
}

func TestIntegrationMonitorLegacyFallback(t *testing.T) {
	var richHits, legacyHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/integration/health":
			richHits.Add(1)
			http.NotFound(w, r)
		case "/health":
			legacyHits.Add(1)
			if got := r.Header.Get("X-API-Key"); got != "tenant-key" {
				t.Errorf("legacy probe X-API-Key = %q, want tenant key", got)
			}
			_, _ = w.Write([]byte(`{"connected":true,"logged_in":true}`))
		default:
			t.Errorf("unexpected probe path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if richHits.Load() != 1 || legacyHits.Load() != 1 {
		t.Fatalf("hits = rich %d / legacy %d, want 1/1", richHits.Load(), legacyHits.Load())
	}
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.Process != IntegrationProcessUp || h.Upstream != IntegrationUpstreamLoggedIn || h.DetailCode != "" {
		t.Errorf("legacy healthy = %s/%s/%q, want up/logged_in/no detail", h.Process, h.Upstream, h.DetailCode)
	}
}

// TestIntegrationMonitorLegacyRedirectIsUnhealthy pins the legacy branch of the
// no-redirect guard: a 404 on /integration/health falls back to /health, and a
// 3xx answer there is unhealthy without being parsed. The redirect target must
// never receive the probe (and so never the tenant key).
func TestIntegrationMonitorLegacyRedirectIsUnhealthy(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte(`{"connected":true,"logged_in":true}`))
	}))
	defer target.Close()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/integration/health":
			http.NotFound(w, r)
		case "/health":
			// Answer 302 with a legacy body that would otherwise look healthy.
			w.Header().Set("Location", target.URL+"/health")
			w.WriteHeader(http.StatusFound)
			_, _ = w.Write([]byte(`{"connected":true,"logged_in":true}`))
		default:
			t.Errorf("unexpected probe path %s", r.URL.Path)
		}
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if n := targetHits.Load(); n != 0 {
		t.Fatalf("redirect target received %d probe(s), want 0", n)
	}
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.Process != IntegrationProcessDown || h.DetailCode != IntegrationDetailProbeHTTP3xx {
		t.Errorf("legacy redirect = %s/%s, want down/%s", h.Process, h.DetailCode, IntegrationDetailProbeHTTP3xx)
	}
}

func TestIntegrationMonitorLegacyConnectedFalse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/integration/health" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"connected":false,"logged_in":true}`))
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.Process != IntegrationProcessDown || h.Upstream != IntegrationUpstreamLoggedIn {
		t.Errorf("connected=false = %s/%s, want down/logged_in", h.Process, h.Upstream)
	}
	if h.DetailCode != IntegrationDetailBridgeNotConnected {
		t.Errorf("detail_code = %q, want %q", h.DetailCode, IntegrationDetailBridgeNotConnected)
	}
}

func TestIntegrationMonitorLegacyEmptyBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/integration/health" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.Process != IntegrationProcessUp || h.Upstream != IntegrationUpstreamUnknown {
		t.Errorf("empty body = %s/%s, want up/unknown", h.Process, h.Upstream)
	}
	if h.DetailCode != IntegrationDetailProbeBadBody {
		t.Errorf("detail_code = %q, want %q", h.DetailCode, IntegrationDetailProbeBadBody)
	}
}

func TestIntegrationMonitorLegacyLoggedOutNeverRestarts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/integration/health" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"connected":false,"logged_in":false}`))
	}))
	defer server.Close()

	var restarts atomic.Int32
	d := integrationTestDeclaration(server.URL)
	d.Restart = func(context.Context) error {
		restarts.Add(1)
		return nil
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})
	for i := 0; i < 10; i++ {
		m.RunOnce(context.Background())
	}
	if restarts.Load() != 0 {
		t.Fatalf("restarts = %d, want 0 for a logged-out bridge", restarts.Load())
	}
	got := m.Snapshot()
	if len(got) != 1 || got[0].Upstream != IntegrationUpstreamLoggedOut {
		t.Fatalf("snapshot = %+v, want one logged_out entry", got)
	}
}

func TestIntegrationMonitorConnectedFalseRestarts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/integration/health" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"connected":false,"logged_in":true}`))
	}))
	defer server.Close()

	var restarts atomic.Int32
	d := integrationTestDeclaration(server.URL)
	d.Restart = func(context.Context) error {
		restarts.Add(1)
		return nil
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})
	for i := 0; i < 3; i++ {
		m.RunOnce(context.Background())
	}
	if restarts.Load() != 1 {
		t.Fatalf("restarts = %d, want 1 after 3 failed probes", restarts.Load())
	}
	got := m.Snapshot()
	if len(got) != 1 || got[0].RestartCount != 1 || got[0].LastRestartAt == nil {
		t.Fatalf("snapshot = %+v, want a reported restart", got)
	}
}

func TestIntegrationMonitorRestartCapPerHour(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()

	var restarts atomic.Int32
	d := integrationTestDeclaration(server.URL)
	d.Restart = func(context.Context) error {
		restarts.Add(1)
		return nil
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})
	for i := 0; i < 12; i++ {
		m.RunOnce(context.Background())
	}
	if restarts.Load() != 3 {
		t.Fatalf("restarts = %d, want the cap of 3 per hour", restarts.Load())
	}
	if got := m.Snapshot(); len(got) != 1 || got[0].RestartCount != 3 {
		t.Fatalf("snapshot = %+v, want restart_count 3", got)
	}
}

func TestIntegrationMonitorNoDeclarationsNoGoroutine(t *testing.T) {
	before := runtime.NumGoroutine()
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return nil },
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if m.Start(ctx) {
		t.Fatal("Start() = true with no declarations, want false")
	}
	if got := m.Snapshot(); got != nil {
		t.Fatalf("Snapshot() = %+v, want nil", got)
	}
	time.Sleep(20 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines grew from %d to %d with no declarations", before, after)
	}
}

func TestIntegrationMonitorReusesOneClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"schema":"integration-health/1","process":"up","upstream":"logged_in"}`))
	}))
	defer server.Close()

	d := integrationTestDeclaration(server.URL)
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})
	before := runtime.NumGoroutine()
	for i := 0; i < 50; i++ {
		m.RunOnce(context.Background())
	}
	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+8 {
		t.Fatalf("goroutines grew from %d to %d over 50 passes; the client/transport is not reused", before, after)
	}
}

func TestIntegrationMonitorCadence(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"schema":"integration-health/1","process":"up","upstream":"logged_in"}`))
	}))
	defer server.Close()

	d := integrationTestDeclaration(server.URL)
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Interval:     20 * time.Millisecond,
		ProbeTimeout: time.Second,
	})
	ctx, cancel := context.WithCancel(context.Background())
	go m.Run(ctx)
	time.Sleep(260 * time.Millisecond)
	cancel()
	// An immediate pass plus ~12 ticker passes. Scheduling jitter is allowed, but
	// an extra per-tick throttle would keep this far below the expected count.
	if got := hits.Load(); got < 8 {
		t.Fatalf("probes = %d in 260ms at a 20ms interval, want near the expected count", got)
	}
}

// TestCollectorIntegrationsHeartbeatPayload pins that the collector only emits
// the integrations key when a provider returns a block; a node with no
// integration is byte-identical to a pre-#1598 heartbeat.
func TestCollectorIntegrationsHeartbeatPayload(t *testing.T) {
	declared := NewCollector(CollectorConfig{
		NodeName: "test-node",
		Integrations: func() []IntegrationHealth {
			return []IntegrationHealth{{
				Schema:      IntegrationHealthSchema,
				Integration: "whatsapp",
				AccountRef:  "tenant-1",
				Process:     IntegrationProcessUp,
				Upstream:    IntegrationUpstreamLoggedIn,
			}}
		},
	})
	st, err := declared.Collect()
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if !strings.Contains(string(data), `"integrations"`) {
		t.Fatalf("heartbeat payload missing integrations: %s", data)
	}

	plain := NewCollector(CollectorConfig{NodeName: "test-node"})
	st, err = plain.Collect()
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	data, err = json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if strings.Contains(string(data), `"integrations"`) {
		t.Fatalf("heartbeat payload has integrations with no declaration: %s", data)
	}
}

// integrationRecordingTransport proves a probe never builds/sends a request.
type integrationRecordingTransport struct {
	calls atomic.Int32
}

func (r *integrationRecordingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.calls.Add(1)
	return nil, context.Canceled
}

// TestIntegrationMonitorProbeRefusesInvalidTarget pins that the tenant key is
// never sent to a registry target that is not literal IPv4 loopback with a valid
// port. The check lives in the probe itself, so a bad declaration that bypasses
// cmd validation still fails closed.
func TestIntegrationMonitorProbeRefusesInvalidTarget(t *testing.T) {
	cases := []struct {
		name string
		base string
	}{
		{"hostname", "http://localhost:19091"},
		{"external", "http://example.com:19091"},
		{"ipv6 loopback", "http://[::1]:19091"},
		{"missing port", "http://127.0.0.1"},
		{"invalid port", "http://127.0.0.1:99999"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &integrationRecordingTransport{}
			d := integrationTestDeclaration(tc.base)
			d.APIKey = strings.Repeat("tenant-secret-", 8)
			got := runIntegrationPass(t, d, func(cfg *IntegrationMonitorConfig) {
				cfg.Client = &http.Client{Transport: transport}
			})
			if n := transport.calls.Load(); n != 0 {
				t.Fatalf("HTTP requests = %d, want 0; the tenant key must never leave loopback", n)
			}
			if len(got) != 1 || got[0].Upstream != IntegrationUpstreamUnknown {
				t.Fatalf("health = %+v, want one unknown upstream entry", got)
			}
			if got[0].DetailCode != IntegrationDetailBridgeUnreachable {
				t.Errorf("detail_code = %q, want %q", got[0].DetailCode, IntegrationDetailBridgeUnreachable)
			}
		})
	}
}

// TestIntegrationMonitorSanitizesBridgeMetadata pins the metadata hygiene rules:
// bridge_version is printable/ASCII/capped, detail_code is a closed enum, and
// account_ref is capped. The bridge body is untrusted input.
func TestIntegrationMonitorSanitizesBridgeMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(IntegrationHealth{
			Schema:        IntegrationHealthSchema,
			Process:       IntegrationProcessUp,
			Upstream:      IntegrationUpstreamLoggedIn,
			AccountRef:    "ignored-by-declaration",
			BridgeVersion: "2.1.0\x1b[31mred\x07!",
			DetailCode:    "bogus_code",
		})
	}))
	defer server.Close()

	d := integrationTestDeclaration(server.URL)
	d.AccountRef = strings.Repeat("a", 100)
	got := runIntegrationPass(t, d, nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.AccountRef != strings.Repeat("a", integrationMaxAccountRefLen) {
		t.Errorf("account_ref len = %d, want capped %d", len(h.AccountRef), integrationMaxAccountRefLen)
	}
	if h.BridgeVersion != "2.1.031mred" {
		t.Errorf("bridge_version = %q, want sanitized printable ASCII", h.BridgeVersion)
	}
	if h.DetailCode != "" {
		t.Errorf("detail_code = %q, want unknown enum dropped", h.DetailCode)
	}
}

// TestIntegrationMonitorBaselineSanitizesDeclaration keeps the legacy/self-heal
// baseline path subject to the same caps as a rich bridge body.
func TestIntegrationMonitorBaselineSanitizesDeclaration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	d := integrationTestDeclaration(server.URL)
	d.AccountRef = strings.Repeat("b", 100)
	d.BridgeVersion = "v1\x00\x1b[31m"
	got := runIntegrationPass(t, d, nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	if len(got[0].AccountRef) != integrationMaxAccountRefLen {
		t.Errorf("account_ref len = %d, want %d", len(got[0].AccountRef), integrationMaxAccountRefLen)
	}
	if got[0].BridgeVersion != "v131m" {
		t.Errorf("bridge_version = %q, want control bytes dropped", got[0].BridgeVersion)
	}
}

// TestIntegrationMonitorSanitizesAccountRefCharset pins that account_ref is
// filtered to the safe opaque-reference charset. A control byte or ANSI escape
// from the environment or registry must never reach the heartbeat or a log line.
func TestIntegrationMonitorSanitizesAccountRefCharset(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"schema":"integration-health/1","process":"up","upstream":"logged_in"}`))
	}))
	defer server.Close()

	d := integrationTestDeclaration(server.URL)
	d.AccountRef = "tenant\x1b[31mred\x07-1"
	got := runIntegrationPass(t, d, nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	if got[0].AccountRef != "tenant31mred-1" {
		t.Errorf("account_ref = %q, want %q", got[0].AccountRef, "tenant31mred-1")
	}
	if strings.ContainsAny(got[0].AccountRef, "\x1b\x07[") {
		t.Errorf("account_ref = %q still contains an ESC, BEL or '['", got[0].AccountRef)
	}
}

// TestIntegrationMonitorDoesNotRestartStoppedBridge pins the explicit-stop
// contract: if the managed container is not running, the operator no longer
// wants it up, so self-heal must not restart it.
func TestIntegrationMonitorDoesNotRestartStoppedBridge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	var restarts atomic.Int32
	d := integrationTestDeclaration(server.URL)
	d.Runtime = func(context.Context) IntegrationRuntimeState { return IntegrationRuntimeStopped }
	d.Restart = func(context.Context) error {
		restarts.Add(1)
		return nil
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})
	for i := 0; i < 6; i++ {
		m.RunOnce(context.Background())
	}
	if n := restarts.Load(); n != 0 {
		t.Fatalf("restarts = %d, want 0 for a stopped bridge", n)
	}
	if snap := m.Snapshot(); len(snap) != 1 || snap[0].RestartCount != 0 {
		t.Fatalf("snapshot = %+v, want no recorded restart", snap)
	}
}

// TestIntegrationMonitorDoesNotCountNoOpRestart pins that a restart command that
// leaves the container stopped is not reported as a successful self-heal.
func TestIntegrationMonitorDoesNotCountNoOpRestart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	var restarts atomic.Int32
	var runningCalls atomic.Int32
	d := integrationTestDeclaration(server.URL)
	d.Runtime = func(context.Context) IntegrationRuntimeState {
		if runningCalls.Add(1) <= 3 {
			return IntegrationRuntimeRunning
		}
		return IntegrationRuntimeCrashed
	}
	d.Restart = func(context.Context) error {
		restarts.Add(1)
		return nil
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})
	for i := 0; i < 4; i++ {
		m.RunOnce(context.Background())
	}
	if n := restarts.Load(); n != 1 {
		t.Fatalf("restart attempts = %d, want exactly one", n)
	}
	if snap := m.Snapshot(); len(snap) != 1 || snap[0].RestartCount != 0 || snap[0].LastRestartAt != nil {
		t.Fatalf("snapshot = %+v, want the no-op restart not counted", snap)
	}
}

// TestIntegrationMonitorStoppedBridgeResetsFailureStreak pins that a stopped
// bridge does not accumulate failures while it is not supposed to be running.
// Otherwise the first failing probe after it is started again would immediately
// trip the restart threshold.
func TestIntegrationMonitorStoppedBridgeResetsFailureStreak(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	var restarts atomic.Int32
	var running atomic.Bool
	d := integrationTestDeclaration(server.URL)
	d.Runtime = func(context.Context) IntegrationRuntimeState {
		if running.Load() {
			return IntegrationRuntimeRunning
		}
		return IntegrationRuntimeStopped
	}
	d.Restart = func(context.Context) error {
		restarts.Add(1)
		return nil
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})

	for i := 0; i < 6; i++ {
		m.RunOnce(context.Background())
	}
	if n := restarts.Load(); n != 0 {
		t.Fatalf("restarts = %d while the bridge is stopped, want 0", n)
	}

	running.Store(true)
	for i := 0; i < 2; i++ {
		m.RunOnce(context.Background())
	}
	if n := restarts.Load(); n != 0 {
		t.Fatalf("restarts = %d after 2 failing probes, want 0 before failThreshold", n)
	}
	m.RunOnce(context.Background())
	if n := restarts.Load(); n != 1 {
		t.Fatalf("restarts = %d after 3 failing probes, want 1", n)
	}
}

// TestIntegrationMonitorTimestampsWithInvalidOffsetStayMarshalable pins that a
// bridge timestamp with a non-RFC3339-marshalable offset (like +24:00) cannot
// make the whole heartbeat un-marshalable. Both timestamps are normalized to UTC;
// any value that still fails is dropped.
func TestIntegrationMonitorTimestampsWithInvalidOffsetStayMarshalable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"schema":"integration-health/1","process":"up","upstream":"logged_in",` +
			`"last_event_at":"2026-12-04T12:00:00+24:00",` +
			`"needs_human":{"kind":"qr","prepared":true,"expires_at":"2026-12-04T12:00:00+24:00"}}`))
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	h := got[0]
	if h.Process != IntegrationProcessUp || h.Upstream != IntegrationUpstreamLoggedIn {
		t.Errorf("health = %s/%s, want up/logged_in", h.Process, h.Upstream)
	}
	want := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	if h.LastEventAt == nil || !h.LastEventAt.Equal(want) {
		t.Errorf("last_event_at = %v, want UTC-normalized %s", h.LastEventAt, want)
	}
	if h.NeedsHuman == nil || h.NeedsHuman.ExpiresAt == nil || !h.NeedsHuman.ExpiresAt.Equal(want) {
		t.Errorf("needs_human = %+v, want expires_at UTC-normalized %s", h.NeedsHuman, want)
	}

	payload, err := json.Marshal(struct {
		Integrations []IntegrationHealth `json:"integrations"`
	}{Integrations: got})
	if err != nil {
		t.Fatalf("heartbeat marshal failed on a bridge timestamp offset: %v", err)
	}
	if !strings.Contains(string(payload), `"integrations"`) {
		t.Fatalf("heartbeat payload missing integrations: %s", payload)
	}
}

// TestIntegrationMonitorDropsOutOfRangeTimestamp pins the year-range guard: a
// value outside year 1..9999 is dropped instead of being forwarded.
func TestIntegrationMonitorDropsOutOfRangeTimestamp(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"schema":"integration-health/1","process":"up","upstream":"logged_in",` +
			`"last_event_at":"0000-01-01T00:00:00Z"}`))
	}))
	defer server.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(server.URL), nil)
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	if got[0].LastEventAt != nil {
		t.Errorf("last_event_at = %v, want out-of-range timestamp dropped", got[0].LastEventAt)
	}
}

// TestIntegrationMonitorDoesNotFollowRedirect pins the no-redirect guard: a
// loopback bridge answering 302 must not cause the tenant key (or any probe) to
// reach the redirect target. A 3xx reply is unhealthy and is not parsed.
func TestIntegrationMonitorDoesNotFollowRedirect(t *testing.T) {
	var targetHits atomic.Int32
	var targetKey atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		if r.Header.Get("X-API-Key") != "" {
			targetKey.Store(true)
		}
		_, _ = w.Write([]byte(`{"schema":"integration-health/1","process":"up","upstream":"logged_in"}`))
	}))
	defer target.Close()

	var redirectKey atomic.Bool
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "" {
			redirectKey.Store(true)
		}
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirect.Close()

	got := runIntegrationPass(t, integrationTestDeclaration(redirect.URL), nil)
	if n := targetHits.Load(); n != 0 {
		t.Fatalf("redirect target received %d probe(s), want 0", n)
	}
	if targetKey.Load() {
		t.Fatal("the tenant key was sent to the redirect target")
	}
	if !redirectKey.Load() {
		t.Fatal("the redirecting bridge did not receive the tenant key; the test did not exercise the guard")
	}
	if len(got) != 1 {
		t.Fatalf("integrations = %+v, want one", got)
	}
	if got[0].Process != IntegrationProcessDown || got[0].DetailCode != IntegrationDetailProbeHTTP3xx {
		t.Errorf("redirect = %s/%s, want down/%s", got[0].Process, got[0].DetailCode, IntegrationDetailProbeHTTP3xx)
	}
}

// TestIntegrationMonitorStoppedContainerSkipsProbe pins that a bridge whose
// container is known stopped is not probed at all, so the tenant key never
// leaves the node while the operator has it stopped.
func TestIntegrationMonitorStoppedContainerSkipsProbe(t *testing.T) {
	var hits atomic.Int32
	var keySeen atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("X-API-Key") != "" {
			keySeen.Store(true)
		}
		_, _ = w.Write([]byte(`{"schema":"integration-health/1","process":"up","upstream":"logged_in"}`))
	}))
	defer server.Close()

	var restarts atomic.Int32
	d := integrationTestDeclaration(server.URL)
	d.Runtime = func(context.Context) IntegrationRuntimeState { return IntegrationRuntimeStopped }
	d.Restart = func(context.Context) error {
		restarts.Add(1)
		return nil
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})
	for i := 0; i < 6; i++ {
		m.RunOnce(context.Background())
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("probes = %d for a stopped container, want 0", n)
	}
	if keySeen.Load() {
		t.Fatal("the tenant key was sent while the container was stopped")
	}
	if n := restarts.Load(); n != 0 {
		t.Fatalf("restarts = %d, want 0", n)
	}
	if snap := m.Snapshot(); len(snap) != 1 || snap[0].Process != IntegrationProcessDown {
		t.Fatalf("snapshot = %+v, want one down entry", snap)
	}
}

// TestIntegrationMonitorRestartsCrashedBridge pins the operator-stop versus
// crash split: a container that exited with no operator stop recorded is a
// crash, so self-heal restarts it (within the failure threshold and cap) instead
// of leaving it down. It is reported down in the meantime and is never probed.
func TestIntegrationMonitorRestartsCrashedBridge(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"schema":"integration-health/1","process":"up","upstream":"logged_in"}`))
	}))
	defer server.Close()

	var restarts atomic.Int32
	d := integrationTestDeclaration(server.URL)
	d.Runtime = func(context.Context) IntegrationRuntimeState {
		if restarts.Load() == 0 {
			return IntegrationRuntimeCrashed
		}
		return IntegrationRuntimeRunning
	}
	d.Restart = func(context.Context) error {
		restarts.Add(1)
		return nil
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})
	for i := 0; i < 2; i++ {
		m.RunOnce(context.Background())
		if snap := m.Snapshot(); len(snap) != 1 || snap[0].Process != IntegrationProcessDown ||
			snap[0].DetailCode != IntegrationDetailBridgeUnreachable {
			t.Fatalf("pass %d snapshot = %+v, want a down bridge_unreachable entry", i, snap)
		}
	}
	if n := restarts.Load(); n != 0 {
		t.Fatalf("restarts = %d before failThreshold, want 0", n)
	}
	m.RunOnce(context.Background())
	if n := restarts.Load(); n != 1 {
		t.Fatalf("restarts = %d after a crashed bridge failed 3 passes, want 1", n)
	}
	if snap := m.Snapshot(); len(snap) != 1 || snap[0].RestartCount != 1 {
		t.Fatalf("snapshot = %+v, want the crash restart recorded", snap)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("probes = %d for a crashed container, want 0", n)
	}
}

// TestIntegrationMonitorRuntimeErrorReportsUnknown pins that a runtime-check
// error (compose ps/inspect failed or timed out) reads as process unknown, not
// down, and never restarts the bridge. Unknown stays distinct from the down
// reported for an operator stop.
func TestIntegrationMonitorRuntimeErrorReportsUnknown(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	var restarts atomic.Int32
	d := integrationTestDeclaration(server.URL)
	d.Runtime = func(context.Context) IntegrationRuntimeState { return IntegrationRuntimeUnknown }
	d.Restart = func(context.Context) error {
		restarts.Add(1)
		return nil
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations: func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:          func() time.Time { return integrationTestNow },
		ProbeTimeout: time.Second,
	})
	for i := 0; i < 6; i++ {
		m.RunOnce(context.Background())
	}
	snap := m.Snapshot()
	if len(snap) != 1 || snap[0].Process != IntegrationProcessUnknown {
		t.Fatalf("snapshot = %+v, want one entry with process %q", snap, IntegrationProcessUnknown)
	}
	if n := restarts.Load(); n != 0 {
		t.Fatalf("restarts = %d after runtime-check errors, want 0", n)
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("probes = %d while the runtime was unknown, want 0", n)
	}
}

// TestIntegrationMonitorRuntimeCheckHonorsPassContext pins that the runtime check
// runs under a context derived from the pass: cancelling the pass (shutdown)
// returns promptly instead of waiting out the check's own timeout.
func TestIntegrationMonitorRuntimeCheckHonorsPassContext(t *testing.T) {
	d := integrationTestDeclaration("http://127.0.0.1:1")
	entered := make(chan struct{})
	d.Runtime = func(ctx context.Context) IntegrationRuntimeState {
		close(entered)
		<-ctx.Done()
		return IntegrationRuntimeUnknown
	}
	m := NewIntegrationMonitor(IntegrationMonitorConfig{
		Declarations:   func() []IntegrationDeclaration { return []IntegrationDeclaration{d} },
		Now:            func() time.Time { return integrationTestNow },
		ProbeTimeout:   time.Second,
		RuntimeTimeout: time.Minute,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.RunOnce(ctx)
	}()
	<-entered
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunOnce did not return after the pass context was cancelled")
	}
}
