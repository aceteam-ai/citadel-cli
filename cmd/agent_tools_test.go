// cmd/agent_tools_test.go
package cmd

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

func TestAgentDoctorHealthy(t *testing.T) {
	s := worker.NewWorkerState()
	s.SetIdentity("w", "redis-api", "citadel-workers", "1008", "org-x")
	s.SetQueues([]string{"jobs:v1:shell:org_x"})
	s.SetPerNodeQueue("jobs:v1:shell:org_x:node:1008")
	s.RecordConsumeStatus(200, "")
	s.RecordPoll()

	d := agentDoctor(s.Snapshot())
	if healthy, _ := d["healthy"].(bool); !healthy {
		t.Fatalf("expected healthy node, got %+v", d)
	}
}

func TestAgentDoctorMissingHeadscaleID(t *testing.T) {
	s := worker.NewWorkerState()
	s.SetIdentity("w", "redis-api", "citadel-workers", "", "org-x") // no headscale id
	s.RecordConsumeStatus(200, "")
	s.RecordPoll()

	d := agentDoctor(s.Snapshot())
	if healthy, _ := d["healthy"].(bool); healthy {
		t.Fatalf("expected unhealthy when headscale id missing")
	}
	diag, _ := d["diagnosis"].(string)
	if !strings.Contains(diag, "Headscale node ID") {
		t.Fatalf("diagnosis should mention Headscale node ID, got %q", diag)
	}
}

func TestAgentDoctorConsume400(t *testing.T) {
	// The #3924-class failure: identity is fine, per-node stream subscribed,
	// polling, but consume returns 400. Doctor must surface that.
	s := worker.NewWorkerState()
	s.SetIdentity("w", "redis-api", "citadel-workers", "1008", "org-x")
	s.SetPerNodeQueue("jobs:v1:shell:org_x:node:1008")
	s.RecordConsumeStatus(400, "API error: bad consumer group")
	s.RecordPoll()

	d := agentDoctor(s.Snapshot())
	if healthy, _ := d["healthy"].(bool); healthy {
		t.Fatalf("expected unhealthy on consume 400")
	}
	diag, _ := d["diagnosis"].(string)
	if !strings.Contains(diag, "400") {
		t.Fatalf("diagnosis should mention the 400, got %q", diag)
	}
}

func TestAgentConfigRedacts(t *testing.T) {
	// The agent-facing config response must use the same resolver as the
	// worker/CLI. In particular, it must not synthesize ~/.citadel-node from
	// the current process HOME: the configured machine node directory may be
	// /home/owner/citadel-node instead.
	original := getAgentNodeConfigDir
	t.Cleanup(func() { getAgentNodeConfigDir = original })
	const resolvedNodeDir = "/home/owner/citadel-node"
	getAgentNodeConfigDir = func() string { return resolvedNodeDir }

	cfg := agentConfig("node-1", "https://aceteam.ai", "org-x", []string{"jobs:v1:shell:org_x"})
	// Should never include secret fields.
	for k := range cfg {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "token") || strings.Contains(lk, "password") || strings.Contains(lk, "secret") {
			t.Fatalf("agentConfig leaked a secret field: %s", k)
		}
	}
	if cfg["org_id"] != "org-x" || cfg["api_base_url"] != "https://aceteam.ai" {
		t.Fatalf("agentConfig missing expected fields: %+v", cfg)
	}
	if got := cfg["node_config_dir"]; got != resolvedNodeDir {
		t.Fatalf("node_config_dir = %q, want worker/CLI-resolved path %q", got, resolvedNodeDir)
	}
}

func TestAgentTailLogsFilters(t *testing.T) {
	// Point HOME at a temp dir with a synthetic log file.
	tmp := t.TempDir()
	useCmdFixtureHome(t, tmp)
	logDir := filepath.Join(tmp, ".citadel-cli", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Format("15:04:05")
	content := strings.Join([]string{
		"[" + now + "] [CITADEL] info: worker started",
		"[" + now + "] [CITADEL] error: consume failed status 400",
		"[" + now + "] [CITADEL] info: subscribed to per-node stream",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "latest.log"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := struct {
		Lines int
		Level string
		Grep  string
		Since string
	}{Lines: 100}

	// No filter: all 3 lines.
	out, err := agentTailLogs(opts)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(strings.Split(strings.TrimSpace(out), "\n")); n != 3 {
		t.Fatalf("expected 3 lines, got %d: %q", n, out)
	}

	// Grep filter.
	opts.Grep = "per-node"
	out, _ = agentTailLogs(opts)
	if !strings.Contains(out, "per-node") || strings.Contains(out, "worker started") {
		t.Fatalf("grep filter failed: %q", out)
	}

	// Level filter (error).
	opts.Grep = ""
	opts.Level = "error"
	out, _ = agentTailLogs(opts)
	if !strings.Contains(out, "400") || strings.Contains(out, "worker started") {
		t.Fatalf("level filter failed: %q", out)
	}
}

// TestAgentTailLogsLongLine reproduces the bug where a single log line longer
// than bufio.Scanner's buffer aborted the whole read with "bufio.Scanner: token
// too long", surfacing as `citadel_logs failed: ... 500: error reading log`.
// The reader must return the (truncated) long line without error, and must not
// drop a following final line that has no trailing newline.
func TestAgentTailLogsLongLine(t *testing.T) {
	tmp := t.TempDir()
	useCmdFixtureHome(t, tmp)
	logDir := filepath.Join(tmp, ".citadel-cli", "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// ~2 MiB single line: exceeds both bufio.Scanner's 64 KiB default and the
	// former 1 MiB Buffer cap, so the old code would have hard-failed here.
	longLine := "[00:00:00] [CITADEL] error: " + strings.Repeat("X", 2<<20)
	// A trailing line WITHOUT a newline verifies ReadString's final-token handling.
	content := longLine + "\n[00:00:01] [CITADEL] info: last line no newline"
	if err := os.WriteFile(filepath.Join(logDir, "latest.log"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := struct {
		Lines int
		Level string
		Grep  string
		Since string
	}{Lines: 100}

	out, err := agentTailLogs(opts)
	if err != nil {
		t.Fatalf("long line must not error, got: %v", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 lines, got %d", len(lines))
	}
	// Long line is truncated to the display cap plus marker, not returned whole.
	if !strings.Contains(lines[0], "…[truncated]") {
		t.Fatalf("expected truncation marker on long line")
	}
	if len(lines[0]) > maxLogLineBytes+len("…[truncated]") {
		t.Fatalf("long line not truncated to cap: len=%d", len(lines[0]))
	}
	// Final newline-less line must be preserved (not dropped by EOF handling).
	if lines[1] != "[00:00:01] [CITADEL] info: last line no newline" {
		t.Fatalf("final newline-less line lost or altered: %q", lines[1])
	}
}

func TestAgentNodeInfoFields(t *testing.T) {
	info := agentNodeInfo("node-1", "1008", "org-x", time.Now().Add(-time.Minute))
	if info["node_name"] != "node-1" {
		t.Fatalf("node_name wrong: %+v", info)
	}
	if info["headscale_node_id"] != "1008" || info["fabric_node_id"] != "1008" {
		t.Fatalf("node id fields wrong: %+v", info)
	}
	if up, _ := info["uptime_seconds"].(int64); up < 50 {
		t.Fatalf("uptime should be ~60s, got %d", up)
	}
}

// TestAgentNodeInfoPendingUpdate covers the split-brain case (issue #922):
// ApplyUpdate succeeded and persisted state.CurrentVersion, but Restart()
// never happened (or an external installer swapped the binary), so the
// running Version still lags what's staged on disk. agentNodeInfo must
// surface that gap via loadUpdateState's seam, without touching a real
// state.json on this host.
func TestAgentNodeInfoPendingUpdate(t *testing.T) {
	origVersion, origLoad := Version, loadUpdateState
	defer func() { Version, loadUpdateState = origVersion, origLoad }()
	Version = "v1.0.0"

	loadUpdateState = func() (*update.State, error) {
		return &update.State{CurrentVersion: "v1.1.0"}, nil
	}
	info := agentNodeInfo("node-1", "1008", "org-x", time.Now())
	if info["pending_version"] != "v1.1.0" {
		t.Fatalf("pending_version = %v, want v1.1.0", info["pending_version"])
	}
	if info["restart_required"] != true {
		t.Fatalf("restart_required = %v, want true", info["restart_required"])
	}
}

// TestAgentNodeInfoNoPendingUpdate pins the no-op case: when the staged
// version matches the running one (or no update was ever recorded), the
// payload must stay byte-identical to today -- neither field is added.
func TestAgentNodeInfoNoPendingUpdate(t *testing.T) {
	origVersion, origLoad := Version, loadUpdateState
	defer func() { Version, loadUpdateState = origVersion, origLoad }()
	Version = "v1.0.0"

	cases := []struct {
		name           string
		runningVersion string
		load           func() (*update.State, error)
	}{
		{"versions equal", "v1.0.0", func() (*update.State, error) {
			return &update.State{CurrentVersion: "v1.0.0"}, nil
		}},
		{"versions equal with staged tag prefix", "1.0.0", func() (*update.State, error) {
			return &update.State{CurrentVersion: "v1.0.0"}, nil
		}},
		{"older recorded install", "v2.202.0", func() (*update.State, error) {
			return &update.State{CurrentVersion: "v2.97.0"}, nil
		}},
		{"equal precedence with build metadata", "v2.202.0+running", func() (*update.State, error) {
			return &update.State{CurrentVersion: "v2.202.0+other"}, nil
		}},
		{"invalid recorded version", "v2.202.0", func() (*update.State, error) {
			return &update.State{CurrentVersion: "broken"}, nil
		}},
		{"no state recorded", "v1.0.0", func() (*update.State, error) {
			return &update.State{}, nil
		}},
		{"state load error", "v1.0.0", func() (*update.State, error) {
			return nil, os.ErrNotExist
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			Version = tc.runningVersion
			loadUpdateState = tc.load
			info := agentNodeInfo("node-1", "1008", "org-x", time.Now())
			if _, ok := info["pending_version"]; ok {
				t.Errorf("pending_version present, want absent: %+v", info)
			}
			if _, ok := info["restart_required"]; ok {
				t.Errorf("restart_required present, want absent: %+v", info)
			}
		})
	}
}

// TestAgentWorkerRestartServiceManaged verifies that when the process is
// service-managed (systemd sets INVOCATION_ID), a remote restart asks the
// service manager for an EXPLICIT unit restart (issue #1557) instead of
// exiting non-zero. A non-zero exit is an auto-restart to systemd, so repeated
// intentional restarts would climb the RestartSteps backoff to the 300s cap.
func TestAgentWorkerRestartServiceManaged(t *testing.T) {
	root := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		t.Setenv(key, filepath.Join(root, key))
	}
	outbound := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("synthetic wrong edge"))
	}))
	defer outbound.Close()
	state := worker.NewWorkerState()
	client := redisapi.NewClient(redisapi.ClientConfig{BaseURL: outbound.URL, Token: "synthetic-device", PlatformObserver: state.ObservePlatform})
	defer client.Close()
	if err := client.Ping(context.Background()); err == nil || state.Snapshot().PlatformFailingSince == nil {
		t.Fatal("fixture did not establish failed outbound platform calls")
	}
	t.Setenv("INVOCATION_ID", "test-unit-123")
	restarted, exited := make(chan struct{}, 1), make(chan int, 1)
	origRestart, origExit, origDelay := restartManagedWorkerUnit, processExiter, serviceRestartDelay
	restartManagedWorkerUnit = func() error { restarted <- struct{}{}; return nil }
	processExiter = func(code int) { exited <- code }
	serviceRestartDelay = 1 * time.Millisecond
	defer func() {
		restartManagedWorkerUnit, processExiter, serviceRestartDelay = origRestart, origExit, origDelay
	}()

	res, err := buildAgentProviders(context.Background(), agentProviderDeps{state: state}).WorkerRestart()
	if err != nil {
		t.Fatalf("agentWorkerRestart() error = %v", err)
	}
	m := res.(map[string]any)
	if m["ok"] != true || m["restarting"] != true {
		t.Errorf("result = %+v, want ok=true restarting=true", m)
	}
	select {
	case <-restarted:
	case <-time.After(time.Second):
		t.Fatal("explicit unit restart was never requested")
	}
	select {
	case code := <-exited:
		t.Fatalf("process exited with %d although the unit was restarted", code)
	default:
	}
}

// TestAgentWorkerRestartFallsBackToExit verifies the fallback for a managed
// process whose unit cannot be restarted explicitly (no single verified unit,
// missing permission): the historical non-zero exit still gets the process
// relaunched, just at the cost of the backoff ladder (issue #1557).
func TestAgentWorkerRestartFallsBackToExit(t *testing.T) {
	t.Setenv("INVOCATION_ID", "test-unit-123")
	exited := make(chan int, 1)
	origRestart, origExit, origDelay := restartManagedWorkerUnit, processExiter, serviceRestartDelay
	restartManagedWorkerUnit = func() error { return errors.New("synthetic unit restart unavailable") }
	processExiter = func(code int) { exited <- code }
	serviceRestartDelay = 1 * time.Millisecond
	defer func() {
		restartManagedWorkerUnit, processExiter, serviceRestartDelay = origRestart, origExit, origDelay
	}()

	res, err := agentWorkerRestart()
	if err != nil {
		t.Fatalf("agentWorkerRestart() error = %v", err)
	}
	if m := res.(map[string]any); m["ok"] != true || m["restarting"] != true {
		t.Errorf("result = %+v, want ok=true restarting=true", res)
	}
	select {
	case code := <-exited:
		if code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
	case <-time.After(time.Second):
		t.Fatal("fallback process exit was never scheduled")
	}
}

// TestAgentWorkerRestartNotServiceManaged verifies the safety guard: when
// nothing will restart the process, a remote restart must NOT exit -- it returns
// guidance instead, so it can never leave the node dead.
func TestAgentWorkerRestartNotServiceManaged(t *testing.T) {
	t.Setenv("INVOCATION_ID", "")
	origExit := processExiter
	processExiter = func(int) { t.Fatal("must not exit when not service-managed") }
	defer func() { processExiter = origExit }()

	res, err := agentWorkerRestart()
	if err != nil {
		t.Fatalf("agentWorkerRestart() error = %v", err)
	}
	if m := res.(map[string]any); m["ok"] != false {
		t.Errorf("result = %+v, want ok=false (guidance, no exit)", m)
	}
	time.Sleep(5 * time.Millisecond) // give any errant goroutine a chance to fire
}

// TestAgentDoctorUnresolvedIDReportsDeclineNotFallback pins the WORDING, which
// is the whole product of this diagnostic. Before citadel-cli#654 an
// unidentified node claimed addressed jobs off the shared stream; now it
// declines them. The doctor's old text ("fall back to the shared org stream
// where a peer may claim them") described the removed fail-open and would send
// an operator hunting for a peer that stole the job -- when in fact nothing ran
// it at all. A test on `healthy` alone cannot catch a diagnosis that is
// confidently wrong, so assert on the text.
func TestAgentDoctorUnresolvedIDReportsDeclineNotFallback(t *testing.T) {
	s := worker.NewWorkerState()
	s.SetIdentity("w", "redis-api", "citadel-workers", "", "org-x")
	s.SetPerNodeQueue("")
	s.RecordConsumeStatus(200, "")
	s.RecordPoll()

	d := agentDoctor(s.Snapshot())
	diag, _ := d["diagnosis"].(string)
	if !strings.Contains(diag, "declines") {
		t.Errorf("diagnosis must say the node DECLINES addressed jobs, got %q", diag)
	}
	if strings.Contains(diag, "fall back to the shared org stream where a peer may claim them") {
		t.Errorf("diagnosis still describes the removed fail-open, got %q", diag)
	}

	// The per-check detail carries the same correction, since an agent reading
	// the checks array may never render the prose diagnosis.
	checks, _ := d["checks"].([]map[string]any)
	var detail string
	for _, c := range checks {
		if c["name"] == "headscale_node_id_resolved" {
			detail, _ = c["detail"].(string)
		}
	}
	if !strings.Contains(detail, "declines") {
		t.Errorf("headscale_node_id_resolved detail must say the node declines addressed jobs, got %q", detail)
	}
}

// TestWorkerLivenessCarriesIdentityUnresolved pins the heartbeat half of
// citadel-cli#654. Without it the signal exists only on the node's own /agent
// snapshot, and the PLATFORM -- which is what actually notices a degraded node
// across a fleet -- still sees nothing but a healthy-looking worker.
//
// The failure this guards against is not a wrong value but a DROPPED one:
// workerLivenessFrom is a hand-maintained field-by-field copy, so a field added
// to WorkerSnapshot and forgotten here vanishes silently with everything still
// compiling and every other test passing.
func TestWorkerLivenessCarriesIdentityUnresolved(t *testing.T) {
	degraded := worker.NewWorkerState()
	degraded.SetIdentity("w", "redis-api", "citadel-somehost", "", "org-x")
	if !workerLivenessFrom(degraded.Snapshot()).IdentityUnresolved {
		t.Error("heartbeat liveness must report identity_unresolved when the Headscale ID is empty")
	}

	healthy := worker.NewWorkerState()
	healthy.SetIdentity("w", "redis-api", "citadel-node-4321", "4321", "org-x")
	if workerLivenessFrom(healthy.Snapshot()).IdentityUnresolved {
		t.Error("heartbeat liveness must not report identity_unresolved once the Headscale ID resolved")
	}
}

// TestWorkerLivenessFromCarriesRateLimitWindow pins the hand-copied projection
// of the platform 429 window (citadel-cli#1677).
func TestWorkerLivenessFromCarriesRateLimitWindow(t *testing.T) {
	since := time.Now().Add(-time.Minute)
	got := workerLivenessFrom(worker.WorkerSnapshot{RateLimitedSince: &since, LastRetryAfterSeconds: 9})
	if got.RateLimitedSince == nil || !got.RateLimitedSince.Equal(since) || got.LastRetryAfterSeconds != 9 {
		t.Fatalf("rate-limit window lost in projection: %+v", got)
	}
}

// selfMeshIPs feeds the status server's self-origin gate. It must read both
// assigned mesh addresses through one bounded lookup and fail closed when that
// lookup cannot produce them (citadel-cli#2123).
func TestSelfMeshIPsReturnsBothAssignedAddresses(t *testing.T) {
	orig := selfMeshAddrs
	t.Cleanup(func() { selfMeshAddrs = orig })
	selfMeshAddrs = func(ctx context.Context) ([]netip.Addr, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("self mesh address lookup must be bounded")
		}
		return []netip.Addr{netip.MustParseAddr("100.64.0.9"), netip.MustParseAddr("fd00::9")}, nil
	}

	got := selfMeshIPs()
	want := []netip.Addr{netip.MustParseAddr("100.64.0.9"), netip.MustParseAddr("fd00::9")}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("self mesh IPs = %v, want %v", got, want)
	}
}

func TestSelfMeshIPsFailsClosed(t *testing.T) {
	orig := selfMeshAddrs
	t.Cleanup(func() { selfMeshAddrs = orig })
	for _, tc := range []struct {
		name  string
		addrs []netip.Addr
		err   error
	}{
		{"lookup error", nil, errors.New("mesh unavailable")},
		// Addresses returned together with an error must be discarded: an
		// incomplete or failed lookup yields no trusted self addresses.
		{"lookup error with addresses", []netip.Addr{netip.MustParseAddr("100.64.0.9"), netip.MustParseAddr("fd00::9")}, errors.New("mesh unavailable")},
		{"lookup timeout", nil, context.DeadlineExceeded},
		{"no assigned address", []netip.Addr{}, nil},
		{"nil address list", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selfMeshAddrs = func(context.Context) ([]netip.Addr, error) {
				return tc.addrs, tc.err
			}
			if got := selfMeshIPs(); len(got) != 0 {
				t.Fatalf("self mesh IPs = %v, want none", got)
			}
		})
	}
}

func TestSelfMeshIPsBoundsSlowLookup(t *testing.T) {
	orig := selfMeshAddrs
	t.Cleanup(func() { selfMeshAddrs = orig })
	selfMeshAddrs = func(ctx context.Context) ([]netip.Addr, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}

	started := time.Now()
	got := selfMeshIPs()
	elapsed := time.Since(started)
	if len(got) != 0 {
		t.Fatalf("self mesh IPs = %v, want none after a stalled lookup", got)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("stalled lookup was not bounded: took %s", elapsed)
	}
}

// Admitting the node's own mesh IPv6 as a self address is only safe while the
// exposure target guards refuse it on the node's listener ports.
func TestExposeGuardsRefuseSelfMeshIPv6OnOwnListenerPorts(t *testing.T) {
	origSelf, origMesh, origAddrs := selfMeshAddrs, platformMeshAddrs, platformInterfaceAddrs
	oldCommand, oldStatusPort := ownServerCommand, workStatusPort
	t.Cleanup(func() {
		selfMeshAddrs, platformMeshAddrs, platformInterfaceAddrs = origSelf, origMesh, origAddrs
		ownServerCommand, workStatusPort = oldCommand, oldStatusPort
	})
	mesh := []netip.Addr{netip.MustParseAddr("100.64.0.9"), netip.MustParseAddr("fd00::9")}
	selfMeshAddrs = func(context.Context) ([]netip.Addr, error) { return mesh, nil }
	platformMeshAddrs = func(context.Context) ([]netip.Addr, bool, error) { return mesh, true, nil }
	platformInterfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	ownServerCommand = "work"
	workStatusPort = 18080
	t.Setenv("CITADEL_CONTROL_PORT", "18444")

	found := false
	for _, ip := range selfMeshIPs() {
		found = found || ip == netip.MustParseAddr("fd00::9")
	}
	if !found {
		t.Fatal("mesh IPv6 missing from self addresses")
	}
	for _, port := range []int{18080, 18444} {
		target := net.JoinHostPort("fd00::9", strconv.Itoa(port))
		if _, err := platformTarget(9000, target); !errors.Is(err, errOwnServerTarget) {
			t.Errorf("target %q: error = %v, want own-server refusal", target, err)
		}
	}
	if target, err := platformTarget(9000, "[fd00::9]:18081"); err != nil || target != "[fd00::9]:18081" {
		t.Errorf("non-listener mesh IPv6 target: target = %q, error = %v", target, err)
	}
}

// TestUnitOwnsProcess verifies the guard that keeps an explicit restart from
// targeting a discovered unit that merely runs the same executable but did not
// launch this process.
func TestUnitOwnsProcess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cgroup string
		unit   string
		want   bool
	}{
		{name: "system unit", cgroup: "0::/system.slice/citadel-worker.service\n", unit: "citadel-worker", want: true},
		{name: "legacy controller line", cgroup: "1:name=systemd:/system.slice/citadel-worker.service\n", unit: "citadel-worker", want: true},
		{name: "user manager", cgroup: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/citadel-worker.service\n", unit: "citadel-worker", want: true},
		{name: "different unit", cgroup: "0::/system.slice/citadel.service\n", unit: "citadel-worker", want: false},
		{name: "prefix lookalike", cgroup: "0::/system.slice/xcitadel-worker.service\n", unit: "citadel-worker", want: false},
		{name: "suffix lookalike", cgroup: "0::/system.slice/citadel-worker.service.bak\n", unit: "citadel-worker", want: false},
		{name: "empty input", cgroup: "", unit: "citadel-worker", want: false},
		{name: "garbage input", cgroup: "not a cgroup line\n", unit: "citadel-worker", want: false},
		{name: "root path", cgroup: "0::/\n", unit: "citadel-worker", want: false},
		{name: "empty unit name", cgroup: "0::/system.slice/citadel-worker.service\n", unit: "", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := unitOwnsProcess(tc.cgroup, tc.unit); got != tc.want {
				t.Errorf("unitOwnsProcess(%q, %q) = %t, want %t", tc.cgroup, tc.unit, got, tc.want)
			}
		})
	}
}

// TestAttemptManagedUnitRestartFallsBackToExit pins that a unit-ownership (or
// any other restart) refusal still falls back to the non-zero exit, so a node
// is never left dead.
func TestAttemptManagedUnitRestartFallsBackToExit(t *testing.T) {
	origRestart, origExit := restartManagedWorkerUnit, processExiter
	defer func() { restartManagedWorkerUnit, processExiter = origRestart, origExit }()
	restartManagedWorkerUnit = func() error { return errors.New("discovered unit citadel-worker.service does not own this process") }
	exited := make(chan int, 1)
	processExiter = func(code int) { exited <- code }

	attemptManagedUnitRestart()
	select {
	case code := <-exited:
		if code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
	case <-time.After(time.Second):
		t.Fatal("fallback process exit was never requested")
	}
}

// TestAttemptManagedUnitRestartDoesNotExitOnSuccess pins that an accepted
// explicit restart does not also exit the process.
func TestAttemptManagedUnitRestartDoesNotExitOnSuccess(t *testing.T) {
	origRestart, origExit := restartManagedWorkerUnit, processExiter
	defer func() { restartManagedWorkerUnit, processExiter = origRestart, origExit }()
	restarted := false
	restartManagedWorkerUnit = func() error { restarted = true; return nil }
	processExiter = func(int) { t.Error("must not exit once the unit restart was requested") }

	attemptManagedUnitRestart()
	if !restarted {
		t.Fatal("explicit unit restart was never requested")
	}
}
