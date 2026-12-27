// cmd/agent_tools.go
//
// Building blocks for the agent-facing introspection & control tools (issue
// #236). These back the status server's /agent/* HTTP endpoints, which the
// aceteam MCP server wraps as the citadel_* agent tools. The control path is
// the tsnet status server, deliberately NOT the Redis shell-job queue, so an
// agent can diagnose a node whose job consumption is broken.
package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/agentsprobe"
	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/service"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// loadUpdateState is a seam over update.LoadState so agentNodeInfo's
// split-brain check (issue #922) can be exercised hermetically in tests
// without touching this host's real ~/citadel-node/update/state.json.
var loadUpdateState = update.LoadState

// getAgentNodeConfigDir is a seam over network.GetNodeConfigDir. The agent
// config endpoint must report the same machine-convergent directory the worker
// uses, rather than reconstructing a path from the invoking user's HOME.
var getAgentNodeConfigDir = network.GetNodeConfigDir

// getResubscribeNodeID is replaceable so identity changes can be tested
// without consulting the host's live network state.
var getResubscribeNodeID = network.GetGlobalNodeID

// agentIntakeFence permanently drains a runner after its startup identity is
// superseded. The status endpoint may run before the runner is constructed, so
// the fence also remembers a stop requested during that startup window.
type agentIntakeFence struct {
	mu      sync.Mutex
	runner  *worker.Runner
	stopped bool
}

func (f *agentIntakeFence) attach(runner *worker.Runner) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stopped {
		runner.Drain()
	}
	f.runner = runner
}

func (f *agentIntakeFence) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
	if f.runner != nil {
		f.runner.Drain()
	}
}

// agentProviderDeps carries everything buildAgentProviders needs from runWork.
type agentProviderDeps struct {
	state           *worker.WorkerState
	source          worker.JobSource
	intakeFence     *agentIntakeFence
	nodeName        string
	headscaleNodeID string
	role            config.WorkerRole
	baseURL         string
	deviceConfig    *DeviceConfig
	// Empty outside the node worker. Doctor observes existing private
	// housekeeping metadata only; it never creates it or admits cleanup.
	housekeepingJournalDir string
	housekeepingPolicyFile string
	// agentsProbe backs GET /agent/vendor-agents (aceteam #8993 S2). Nil when the
	// probe is disabled or not constructed, which leaves VendorAgents unwired so
	// the endpoint returns 503 rather than a null body.
	agentsProbe *agentsprobe.Service
}

// buildAgentProviders constructs the status.AgentProviders that back the
// /agent/* endpoints (issue #236). Closures capture the live worker state and
// source so introspection and control act on the running process, not via the
// Redis job queue.
func buildAgentProviders(ctx context.Context, d agentProviderDeps) *status.AgentProviders {
	orgID := ""
	if d.deviceConfig != nil {
		orgID = d.deviceConfig.OrgID
	}
	startedAt := time.Now()

	providers := &status.AgentProviders{
		WorkerStatus: func() any {
			return d.state.Snapshot()
		},
		NodeInfo: func() any {
			return agentNodeInfo(d.nodeName, d.headscaleNodeID, orgID, startedAt)
		},
		Doctor: func() any {
			report := agentDoctor(d.state.Snapshot())
			if summary := housekeepingDoctorFromJournal(d.housekeepingJournalDir); summary != nil {
				report["housekeeping"] = summary
			}
			if summary := housekeepingDoctorFromPolicy(d.housekeepingPolicyFile); summary != nil {
				report["housekeeping_policy"] = summary
			}
			return report
		},
		Config: func() any {
			return agentConfig(d.nodeName, d.baseURL, orgID, d.state.Snapshot().Queues)
		},
		Logs: func(q status.LogQuery) (string, error) {
			return agentTailLogs(struct {
				Lines int
				Level string
				Grep  string
				Since string
			}{Lines: q.Lines, Level: q.Level, Grep: q.Grep, Since: q.Since})
		},
		SetLogLevel: func(verbose bool) any {
			debugMode = verbose
			Log("agent: log level set verbose=%v", verbose)
			return map[string]any{"ok": true, "verbose": verbose}
		},
		Resubscribe: func() (any, error) {
			return agentResubscribe(ctx, d, orgID)
		},
		WorkerRestart: func() (any, error) {
			return agentWorkerRestart()
		},
		Expose: func(spec status.ExposeSpec) (any, error) {
			// The "app-" prefix is reserved for hosted-app pod routes (CRAM A1);
			// only the app runner may mint one. Refuse it on the operator control
			// path so an operator cannot shadow an app route.
			if err := refuseReservedAppExposeName(spec.Name, "pick another name"); err != nil {
				return nil, err
			}
			// Delegates to the same live adapter the EXPOSE_SET job uses, so the
			// CLI/MCP path and the job path cannot drift.
			return liveExposeOps{}.Expose(ctx, worker.ExposeRequest{
				Name:          spec.Name,
				Port:          spec.Port,
				ForwardTarget: spec.ForwardTarget,
				Path:          spec.Path,
				Visibility:    spec.Visibility,
				TTLSeconds:    spec.TTLSeconds,
				Creator:       spec.Creator,
				Epoch:         spec.Epoch,
			})
		},
		Unexpose: func(name string) (any, error) {
			if err := refuseReservedAppExposeName(name, "use APP_DESTROY to remove a hosted app"); err != nil {
				return nil, err
			}
			return liveExposeOps{}.Unexpose(ctx, name)
		},
	}

	// Wire the vendor-agents probe pull surface only when a probe service exists
	// (aceteam #8993 S2). Left nil -> the endpoint returns 503. The closure
	// captures runWork's root ctx, NOT the HTTP request ctx, so a disconnecting
	// backend cannot cancel a probe that other ?refresh callers are blocked on.
	if svc := d.agentsProbe; svc != nil {
		providers.VendorAgents = func(refresh bool) (any, error) {
			if refresh {
				return svc.Refresh(ctx, false), nil
			}
			return svc.Get(), nil
		}
	}

	return providers
}

// processExiter is swappable in tests so agentWorkerRestart can be exercised
// without actually terminating the test binary.
var processExiter = func(code int) { os.Exit(code) }

// resetOwnRestartCounter is a seam over service.ResetOwnRestartCounter so tests
// never run systemctl against the unit the test binary happens to be in.
var resetOwnRestartCounter = service.ResetOwnRestartCounter

// exitForIntentionalRestart is the exit behind a deliberate restart (remote
// worker-restart, the worker-control restart job). It first clears this unit's
// systemd restart counter, so the service manager restarts us after the base
// RestartSec instead of a step of the crash backoff (citadel-cli#1557). A
// failed reset is logged and the exit still happens: the restart then only
// waits longer. Crash and wedge exits do not come through here, so a real
// crash loop keeps its backoff.
func exitForIntentionalRestart(code int) {
	if err := resetOwnRestartCounter(context.Background()); err != nil {
		Log("agent: restart counter not reset (%v); the service manager may apply its restart backoff", err)
	}
	processExiter(code)
}

// serviceRestartDelay is the grace window between returning the HTTP result and
// exiting, so the restart acknowledgement flushes to the caller first.
var serviceRestartDelay = 500 * time.Millisecond

// managedByServiceManager reports whether THIS process was launched by a service
// manager that will restart it after a non-zero exit. systemd sets INVOCATION_ID
// on the processes of the units it starts; this is the signal that an exit is a
// restart, not a suicide. Deliberately conservative: if we cannot prove we are
// under such a manager we do NOT exit (that would leave the node dead), and fall
// back to guidance instead. The per-user Windows supervisor (`citadel work
// --background`, citadel-cli#1867) is the other such manager; it is recognised
// by an explicit, verified check, never by faking INVOCATION_ID.
func managedByServiceManager() bool {
	// A Windows service counts too: a non-zero exit runs the SCM's restart
	// recovery action that install configures (citadel-cli#1579).
	return strings.TrimSpace(os.Getenv("INVOCATION_ID")) != "" || supervisedByUserSupervisor() || update.ServiceControlManaged()
}

// agentWorkerRestart is the break-glass remote restart behind
// /agent/worker-restart (issue #548). The prior implementation was a no-op that
// only returned guidance, so a consumption-wedged headless node could only be
// recovered by an operator with shell access. A safe in-place run-loop swap is
// non-trivial (Runner.Run blocks and owns the source), so we instead do the
// thing an operator's `systemctl restart` does: exit non-zero and let the
// service manager restart the process clean -- clearing any leaked/wedged
// handler goroutines. Gated on managedByServiceManager() so we never exit into a
// dead node when nothing will bring us back.
func agentWorkerRestart() (any, error) {
	if !managedByServiceManager() {
		return map[string]any{
			"ok":      false,
			"message": "remote worker restart requires the agent to run under a service manager (systemd) that will restart it; this process is not service-managed. Use /agent/resubscribe to recover a lost subscription, or restart the citadel service manually.",
		}, nil
	}
	Log("agent: remote worker-restart requested; exiting for service-manager restart in %s", serviceRestartDelay)
	go func() {
		time.Sleep(serviceRestartDelay) // let the HTTP acknowledgement flush first
		exitForIntentionalRestart(1)
	}()
	return map[string]any{
		"ok":         true,
		"restarting": true,
		"method":     "process-exit",
		"message":    "worker is restarting via the service manager; it will reconnect and resume consuming shortly",
	}, nil
}

// agentResubscribe re-establishes the per-node shell stream subscription on the
// live source without restarting the process, to recover from a startup race
// where the Headscale node ID was unresolved (issue #236 / #3914).
func agentResubscribe(ctx context.Context, d agentProviderDeps, orgID string) (any, error) {
	// A control source is pinned to the node queue selected at startup. It
	// cannot switch to a new identity in place, even if AddQueue is called.
	if d.role == config.WorkerRoleControl {
		currentID := getResubscribeNodeID(ctx)
		if currentID == "" {
			return map[string]any{"ok": false, "message": "node identity unavailable; cannot verify the control stream subscription"}, nil
		}
		if currentID != d.headscaleNodeID {
			if d.intakeFence == nil {
				return nil, fmt.Errorf("control worker intake fence unavailable")
			}
			d.intakeFence.stop()
			d.state.SetPerNodeQueue("")
			d.state.SetQueues(nil)
			return map[string]any{
				"ok":               false,
				"restart_required": true,
				"message":          "node identity changed; restart the worker to subscribe to its current stream",
			}, nil
		}
	}
	// Re-resolve the Headscale node ID in case it was empty at startup.
	nodeID := d.headscaleNodeID
	if nodeID == "" {
		nodeID = getResubscribeNodeID(ctx)
	}
	if nodeID == "" {
		return map[string]any{
			"ok":      false,
			"message": "Headscale node ID still unresolved; cannot subscribe to the per-node stream. Ensure the VPN is connected.",
		}, nil
	}
	if orgID == "" {
		return map[string]any{
			"ok":      false,
			"message": "org id unknown; cannot build the per-node stream name. Re-run 'citadel init'.",
		}, nil
	}

	perNodeQueue := nodeQueueName(orgID, nodeID)
	wakeChannel := nodeWakeChannel(nodeID)
	switch src := d.source.(type) {
	case *worker.APISource:
		src.AddQueue(perNodeQueue)
		// Re-establish the push-wake subscription alongside the stream (issue
		// #7270). EnableWake is a no-op if already enabled; best-effort otherwise.
		if err := src.EnableWake(ctx, wakeChannel); err != nil {
			Debug("resubscribe: per-node push-wake unavailable (poll-only): %v", err)
		}
	case *worker.RedisSource:
		if err := src.AddQueue(ctx, perNodeQueue); err != nil {
			return nil, fmt.Errorf("failed to subscribe to %s: %w", perNodeQueue, err)
		}
		if err := src.EnableWake(ctx, wakeChannel); err != nil {
			Debug("resubscribe: per-node push-wake unavailable (poll-only): %v", err)
		}
	default:
		return map[string]any{"ok": false, "message": "source does not support resubscription"}, nil
	}
	d.state.SetPerNodeQueue(perNodeQueue)
	switch src := d.source.(type) {
	case *worker.APISource:
		d.state.SetQueues(src.QueueNames())
	case *worker.RedisSource:
		d.state.SetQueues(src.QueueNames())
	}
	Log("agent: resubscribed to per-node stream %s", perNodeQueue)
	return map[string]any{
		"ok":             true,
		"per_node_queue": perNodeQueue,
		"message":        "per-node stream subscription re-established",
	}, nil
}

// agentNodeInfo returns node identity for citadel_node_info: headscale + fabric
// node IDs, version, org, tsnet IP, hostname, uptime, connection state.
func agentNodeInfo(nodeName, headscaleNodeID, orgID string, startedAt time.Time) map[string]any {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	info := map[string]any{
		"node_name":         nodeName,
		"headscale_node_id": headscaleNodeID,
		"fabric_node_id":    headscaleNodeID, // platform targets nodes by headscale id
		"org_id":            orgID,
		"version":           Version,
		"uptime_seconds":    int64(time.Since(startedAt).Seconds()),
		"connected":         false,
	}
	if hn, err := os.Hostname(); err == nil {
		info["hostname"] = hn
	}
	// Split-brain detection (issue #922): the autoupdater persists
	// state.CurrentVersion to state.json right after ApplyUpdate succeeds,
	// BEFORE Restart() is attempted (internal/update/autoupdater.go). If
	// ApplyUpdate succeeded but Restart() failed -- or an external installer
	// swapped the binary without restarting -- state.json's CurrentVersion is
	// the STAGED/on-disk version while Version (above) is still the RUNNING
	// one. Surface only a strictly newer staged release so the platform can
	// prompt a restart; missing/corrupt state.json or an older/equal
	// version adds neither field, leaving the payload unchanged from today.
	if st, err := loadUpdateState(); err == nil && update.StagedVersionIsNewer(st.CurrentVersion, Version) {
		info["pending_version"] = st.CurrentVersion
		info["restart_required"] = true
	}
	if st, err := network.GetGlobalStatus(ctx); err == nil {
		info["connected"] = st.Connected
		info["backend_state"] = st.BackendState
		if st.Hostname != "" {
			info["network_hostname"] = st.Hostname
		}
		if st.IPv4 != "" {
			info["tailscale_ip"] = st.IPv4
		}
		if st.NodeID != "" {
			info["headscale_node_id"] = st.NodeID
			info["fabric_node_id"] = st.NodeID
		}
	}
	return info
}

// maxLogLineBytes caps the length of any single log line returned to the caller.
// A line longer than this is truncated with a marker rather than dropped, so one
// pathological line (e.g. a giant single-line JSON blob) can neither abort the
// read nor bloat the HTTP response.
const maxLogLineBytes = 1 << 20 // 1 MiB

// agentTailLogs reads up to opts.Lines lines from ~/.citadel-cli/logs/latest.log,
// applying optional level/grep/since filters. This is where the previously-lost
// worker stdout now lives, because #234 routed the source LogFn and we now wire
// the runner ActivityFn to Log() (issue #236).
func agentTailLogs(opts struct {
	Lines int
	Level string
	Grep  string
	Since string
}) (string, error) {
	home, err := platform.HomeDir("")
	if err != nil {
		return "", fmt.Errorf("cannot resolve home dir: %w", err)
	}
	logPath := filepath.Join(home, ".citadel-cli", "logs", "latest.log")
	f, err := os.Open(logPath)
	if err != nil {
		return "", fmt.Errorf("cannot open log file %s: %w", logPath, err)
	}
	defer f.Close()

	var since time.Time
	if opts.Since != "" {
		if d, derr := time.ParseDuration(opts.Since); derr == nil {
			since = time.Now().Add(-d)
		}
	}

	// Level filtering is best-effort: log lines are "[HH:MM:SS] [CITADEL] msg",
	// and the routed worker lines are prefixed by their level in the message
	// where present. We match the level token case-insensitively in the line.
	levelFilter := strings.ToLower(strings.TrimSpace(opts.Level))
	grep := strings.ToLower(opts.Grep)

	// Read line-by-line with bufio.Reader.ReadString instead of bufio.Scanner.
	// Scanner hard-fails (bufio.Scanner: token too long) on any line exceeding its
	// buffer cap, which aborted the whole read — precisely when a node is
	// misbehaving and emitting long JSON/stacktrace lines (the case an agent most
	// needs to inspect). ReadString has no token-size limit, so a single long line
	// can never cause the log read to 500. We still truncate any individual line
	// to a sane display cap so one pathological line can't bloat the HTTP response.
	reader := bufio.NewReader(f)
	var matched []string
	for {
		line, readErr := reader.ReadString('\n')
		// Process the line before handling the error: ReadString returns the final
		// newline-less line together with io.EOF, so checking the error first would
		// silently drop it.
		if len(line) > 0 {
			// Match previous scanner.Text() semantics (no trailing newline).
			line = strings.TrimRight(line, "\r\n")
			if len(line) > maxLogLineBytes {
				line = line[:maxLogLineBytes] + "…[truncated]"
			}
			lower := strings.ToLower(line)
			keep := true
			if grep != "" && !strings.Contains(lower, grep) {
				keep = false
			}
			if keep && levelFilter != "" && !strings.Contains(lower, levelFilter) {
				keep = false
			}
			if keep && !since.IsZero() && !logLineAfter(line, since) {
				keep = false
			}
			if keep {
				matched = append(matched, line)
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return "", fmt.Errorf("error reading log: %w", readErr)
		}
	}

	// Keep only the last N lines.
	if opts.Lines > 0 && len(matched) > opts.Lines {
		matched = matched[len(matched)-opts.Lines:]
	}
	return strings.Join(matched, "\n"), nil
}

// logLineAfter reports whether a "[HH:MM:SS] ..." log line is at or after the
// given time (today). Lines without a parseable timestamp are kept (returns
// true) so we never silently drop content.
func logLineAfter(line string, since time.Time) bool {
	if !strings.HasPrefix(line, "[") {
		return true
	}
	end := strings.Index(line, "]")
	if end < 0 {
		return true
	}
	ts := line[1:end]
	parsed, err := time.Parse("15:04:05", ts)
	if err != nil {
		return true
	}
	now := time.Now()
	full := time.Date(now.Year(), now.Month(), now.Day(), parsed.Hour(), parsed.Minute(), parsed.Second(), 0, now.Location())
	return !full.Before(since)
}

// agentDoctor runs the one-shot healthcheck and the "why am I not receiving
// per-node jobs" diagnosis (issue #236). It mirrors the warning branches in
// runWork (Headscale ID empty, org unknown, per-node queue missing, consume
// status != 200) so an agent gets the same conclusions without reading logs.
func agentDoctor(snap worker.WorkerSnapshot) map[string]any {
	checks := []map[string]any{}
	add := func(name string, ok bool, detail string) {
		checks = append(checks, map[string]any{"name": name, "ok": ok, "detail": detail})
	}

	// 1. Network / identity. The empty-ID detail changed with citadel-cli#654:
	// an unidentified node no longer claims addressed work off the shared
	// stream, it DECLINES it. The old wording ("falls back to the shared org
	// stream") described the fail-open this node no longer has, and would send
	// an operator looking for a peer that stole the job when in fact nothing ran
	// it.
	netOK := snap.HeadscaleNodeID != ""
	add("headscale_node_id_resolved", netOK, valueOrEmpty(snap.HeadscaleNodeID,
		"unresolved — this node declines every target_node-addressed job, so node-targeted work times out instead of running here"))

	// 2. Org id known
	orgOK := snap.OrgID != ""
	add("org_id_known", orgOK, valueOrEmpty(snap.OrgID, "unknown (per-node stream skipped)"))

	// 3. Per-node subscription present
	perNodeOK := snap.PerNodeQueue != ""
	add("per_node_stream_subscribed", perNodeOK, valueOrEmpty(snap.PerNodeQueue, "NOT subscribed — per-node jobs will be claimed by a peer on the shared stream"))

	// 4. Consuming recently
	add("worker_consuming", snap.Consuming, fmt.Sprintf("last poll: %s", formatTimePtr(snap.LastPollAt)))

	// 5. Consume HTTP status healthy (API mode). 0 = direct redis / unknown.
	consumeOK := snap.LastConsumeStatus == 0 || snap.LastConsumeStatus == 200
	statusDetail := fmt.Sprintf("last consume HTTP status: %d", snap.LastConsumeStatus)
	if snap.LastConsumeError != "" {
		statusDetail += "; last error: " + snap.LastConsumeError
	}
	add("consume_http_status_ok", consumeOK, statusDetail)

	// 6. Docker/podman engine usable (citadel #767). Distinct concern from
	// job-routing health above -- a node can route jobs fine and still be
	// unable to start any docker-based service (ollama, vllm, ...) because the
	// engine CLI is missing/unlinked or its daemon is unreachable. Surfaced as
	// its own check (not folded into `healthy`, which is specifically the
	// per-node job-routing verdict) so this shows up as a first-class warning
	// instead of a one-line error buried in the activity log.
	dockerHealth := platform.CheckDockerUsable(catalog.SelectContainerRuntime().EngineBin)
	dockerDetail := "usable"
	if !dockerHealth.OK {
		dockerDetail = dockerHealth.String()
	}
	add("docker_usable", dockerHealth.OK, dockerDetail)

	healthy := netOK && orgOK && perNodeOK && snap.Consuming && consumeOK

	diagnosis := "Node looks healthy for per-node job routing."
	switch {
	case !netOK:
		diagnosis = "Headscale node ID is unresolved, so the per-node shell stream was never subscribed AND this node declines every target_node-addressed job (it cannot prove a job is meant for it, and claiming one would run a peer's work here). Node-targeted jobs (terminal_exec, code_*, file reads) aimed at this node therefore time out rather than executing. Try /agent/resubscribe, or restart the worker once the VPN is fully connected."
	case !orgOK:
		diagnosis = "Org ID is unknown, so the per-node shell stream was skipped. Re-run 'citadel init' to repopulate device config."
	case !perNodeOK:
		diagnosis = "The per-node shell stream is not subscribed even though identity is known. Call /agent/resubscribe to re-establish it."
	case !snap.Consuming:
		diagnosis = "The worker has not completed a poll recently — the consume loop may be stuck. Check logs and consider /agent/worker-restart."
	case !consumeOK:
		diagnosis = fmt.Sprintf("The consume requests are being rejected (HTTP %d). The worker is alive but the backend rejects its consume calls. Inspect last_consume_error and the backend.", snap.LastConsumeStatus)
	}

	return map[string]any{
		"healthy":   healthy,
		"checks":    checks,
		"diagnosis": diagnosis,
		"worker":    snap,
	}
}

func valueOrEmpty(v, emptyMsg string) string {
	if v == "" {
		return emptyMsg
	}
	return v
}

func formatTimePtr(t *time.Time) string {
	if t == nil {
		return "never"
	}
	return t.Format(time.RFC3339)
}

// agentConfig returns the effective config with secrets redacted (issue #236).
func agentConfig(nodeName, baseURL, orgID string, queues []string) map[string]any {
	home, _ := platform.HomeDir("")
	return map[string]any{
		"node_name":       nodeName,
		"api_base_url":    baseURL,
		"org_id":          orgID,
		"node_config_dir": getAgentNodeConfigDir(),
		"log_dir":         filepath.Join(home, ".citadel-cli", "logs"),
		"queues":          queues,
		"version":         Version,
		// Secrets (device_api_token, redis password) are intentionally omitted.
	}
}

// selfMeshIPTimeout bounds the per-request mesh address read backing the
// status server's self-origin gate. The gate runs inside a request, so an
// unresponsive local status API must not hold it open.
const selfMeshIPTimeout = 2 * time.Second

// selfMeshAddrs reads this node's assigned mesh addresses. It is a seam so the
// gate can be exercised without a live network.
var selfMeshAddrs = func(ctx context.Context) ([]netip.Addr, error) {
	server := network.Global()
	if server == nil {
		return nil, fmt.Errorf("not connected to AceTeam Network")
	}
	return server.GetIPsContext(ctx)
}

// selfMeshIPs returns this node's own AceTeam Network addresses for the
// status server's self-origin gate (citadel-cli#1318). It is read per request,
// so a re-addressed node is honored without a restart. The lookup is bounded
// to selfMeshIPTimeout, and an error, a timeout or an empty result yields no
// addresses, which the gate treats as fail closed.
func selfMeshIPs() []netip.Addr {
	ctx, cancel := context.WithTimeout(context.Background(), selfMeshIPTimeout)
	defer cancel()
	addrs, err := selfMeshAddrs(ctx)
	if err != nil {
		return nil
	}
	var ips []netip.Addr
	for _, addr := range addrs {
		addr = addr.Unmap()
		if !addr.IsValid() || addr.IsLoopback() || addr.IsUnspecified() {
			continue
		}
		ips = append(ips, addr)
	}
	return ips
}
