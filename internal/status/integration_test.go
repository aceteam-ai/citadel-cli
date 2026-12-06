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
