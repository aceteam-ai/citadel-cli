// cmd/work.go
package cmd

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/agentsprobe"
	"github.com/aceteam-ai/citadel-cli/internal/apps"
	"github.com/aceteam-ai/citadel-cli/internal/cacheindex"
	"github.com/aceteam-ai/citadel-cli/internal/capabilities"
	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/clockstate"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/deskstream"
	"github.com/aceteam-ai/citadel-cli/internal/footprint"
	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/heartbeat"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
	"github.com/aceteam-ai/citadel-cli/internal/nodesession"
	"github.com/aceteam-ai/citadel-cli/internal/nodestate"
	"github.com/aceteam-ai/citadel-cli/internal/pairingdisplay"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/power"
	"github.com/aceteam-ai/citadel-cli/internal/provision"
	"github.com/aceteam-ai/citadel-cli/internal/provisionedservice"
	"github.com/aceteam-ai/citadel-cli/internal/pulse"
	"github.com/aceteam-ai/citadel-cli/internal/rag"
	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
	"github.com/aceteam-ai/citadel-cli/internal/service"
	internalServices "github.com/aceteam-ai/citadel-cli/internal/services"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/stopsignal"
	"github.com/aceteam-ai/citadel-cli/internal/terminal"
	"github.com/aceteam-ai/citadel-cli/internal/tlscert"
	"github.com/aceteam-ai/citadel-cli/internal/tmux"
	"github.com/aceteam-ai/citadel-cli/internal/tmuxinstall"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/aceteam-ai/citadel-cli/internal/usage"
	"github.com/aceteam-ai/citadel-cli/internal/websockify"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
	"github.com/aceteam-ai/citadel-cli/internal/workflow"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
	"github.com/aceteam-ai/citadel-cli/services"
	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

var (
	workRedisURL   string
	workRedisPass  string
	workQueue      string
	workRole       string
	workGroup      string
	workPollMs     int
	workMaxRetries int

	// Status server flags
	workStatusPort    int
	workStatusBindLAN bool
	workBaseURL       string
	workAPIKey        string
	workNodeName      string

	// SSH key sync flags
	workSSHSync     bool
	workSSHSyncMins int

	// Redis status publishing flags
	workRedisStatus   bool
	workDeviceCode    string
	workStatusChannel string

	// Terminal server flags
	workTerminal      bool
	workNoTerminal    bool
	workTerminalHost  string
	workTerminalPort  int
	workTerminalDebug bool

	// Service auto-start flags
	workNoServices   bool
	workWaitServices bool

	// Update check flag
	workNoUpdate bool

	// Footprint sampler flag
	workNoFootprint bool

	// Single-instance guard flag (issues #443 / #435): when true, skip the
	// per-node worker lock so a second worker may run intentionally (e.g. a debug
	// direct-Redis worker alongside the API-mode one in development).
	workNoSingleInstance bool

	// Discover-and-attach overrides (issue #524): when a worker is already
	// running, --attach forces the friendly status banner (even off a TTY) and
	// --no-attach forces the legacy exit-1 refusal. Default is TTY-gated.
	workAttach   bool
	workNoAttach bool

	// Node-key renewer flag (epic #4583): disable the background loop that
	// refreshes the Headscale node key before expiry while online.
	workNoKeyRenew bool

	// Auto-update (periodic self-update) flags
	workAutoUpdate         bool
	workAutoUpdateInterval string

	// Heartbeat stats (Fabric Pulse, citadel-cli#587) interval flag. The
	// feature itself is ON by default with the CITADEL_HEARTBEAT_STATS env
	// kill switch (see internal/pulse).
	workHeartbeatStatsInterval string

	// Capability detection flags
	workCapabilities string
	workAutoDetect   bool

	// Concurrency flag
	workMaxConcurrency int

	// Workspace directory for file-operation handlers
	workWorkspaceDir string

	// Allow read-only file handlers to access paths outside the workspace
	workAllowReadOutsideWorkspace bool

	// Gateway flags
	workGateway          bool
	workNoGateway        bool
	workGatewayPort      int
	workGatewayBind      string
	workGatewayVNC       int
	workGatewayEmbedding int
	workGatewayNoTLS     bool
	workGatewayCertDir   string

	// Egress relay flag (citadel #787): forces the relay on regardless of
	// resolveEgressRelay()'s env/config resolution, mirroring how other
	// work-mode toggles let an explicit flag override the persisted default.
	workEgressRelay bool
)

var workCmd = &cobra.Command{
	Use:   "work",
	Short: "Start services and run the job worker (primary node command)",
	Long: `Unified Citadel worker that starts services and processes jobs.

This is the primary command for running a Citadel node. It:
  1. Auto-starts services from manifest (use --no-services to skip)
  2. Connects to the AceTeam API and consumes jobs via secure proxy
  3. Reports status via pub/sub (enabled by default)
  4. Subscribes to real-time config updates
  5. Starts HTTPS gateway on port 8443 (use --no-gateway to skip)
  6. Starts terminal server on port 7860 (use --no-terminal to skip)

Run 'citadel init' first to authenticate and configure the node.

Examples:
  # Run after citadel init (recommended — gateway + terminal enabled)
  citadel work

  # Disable the HTTPS gateway
  citadel work --no-gateway

  # Disable terminal access
  citadel work --no-terminal

  # Worker only (no gateway, no terminal)
  citadel work --no-gateway --no-terminal

  # Disable status publishing
  citadel work --redis-status=false

  # Run without auto-starting services
  citadel work --no-services`,
	Run: runWork,
}

// Connect-retry backoff bounds. A failed control-plane connect is recoverable,
// so we retry in-process rather than exiting and letting systemd storm.
// These are vars (not consts) so tests can shrink them without real-time sleeps.
var (
	connectBackoffInitial = 2 * time.Second
	connectBackoffMax     = 2 * time.Minute
	// connectRateLimitChunk bounds a SINGLE sleep even when the server asks for
	// a very long wait (e.g. retry_after: 86400). We sleep in chunks and re-check
	// ctx between them so a 24h reset never blocks shutdown -- but we keep
	// sleeping until the full server-requested interval has elapsed before
	// retrying, so we never poll tighter than retry_after (no hammering, #443).
	connectRateLimitChunk = 90 * time.Second
)

// apiConnector is the subset of APISource that connectWithBackoff needs.
// Kept as an interface so tests can exercise the backoff loop without a live API.
type apiConnector interface {
	Connect(ctx context.Context) error
}

// connectWithBackoff retries source.Connect until it succeeds or ctx is
// cancelled. Transient failures use exponential backoff with jitter; a 429
// rate-limit response is honored via its retry_after/reset_at hint (capped per
// sleep so shutdown stays responsive). Returns a non-nil error only when the
// context is cancelled (clean shutdown), never on a connect failure -- the
// process stays up and keeps retrying rather than dying into a restart storm.
func connectWithBackoff(ctx context.Context, source apiConnector) error {
	return connectWithBackoffLabeled(ctx, "Redis API", source)
}

// connectWithBackoffLabeled is connectWithBackoff with the subject named in the
// log lines, so a second caller (the WebSocket pub/sub connect, issue #723) can
// reuse the exact same retry policy -- exponential backoff with jitter, 429
// retry_after honored in full, ctx-aware chunked sleeps -- without its failures
// reading as control-plane failures in the journal. One scheme, one place.
func connectWithBackoffLabeled(ctx context.Context, label string, source apiConnector) error {
	return connectWithBackoffLabeledAndLog(ctx, label, source, Log)
}

// The per-call logger keeps the actual retry-loop diagnostics testable without
// opening the CLI's persistent log or changing process-global logging hooks.
func connectWithBackoffLabeledAndLog(ctx context.Context, label string, source apiConnector, logf func(string, ...interface{})) error {
	backoff := connectBackoffInitial
	attempt := 0
	authReported := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		attempt++
		err := source.Connect(ctx)
		if err == nil {
			if attempt > 1 {
				logf("connected to %s after %d attempt(s)", label, attempt)
			}
			return nil
		}

		// If the context was cancelled mid-connect, this is a clean shutdown.
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Log() is console-visible only with --debug. Surface the first
		// authenticated API refusal on the default path too, while keeping the
		// established in-process retry policy (including 429/offline recovery).
		// Only the typed, fixed-text error is rendered, never an arbitrary
		// wrapping error, response body, URL, or credential.
		if authErr, ok := redisapi.AsAuthorizationError(err); ok {
			if !authReported {
				fmt.Fprintln(os.Stderr, "API authorization:", authErr)
				authReported = true
			}
			err = authErr
		}

		// Decide how long to wait before the next attempt.
		if rle, ok := redisapi.AsRateLimitError(err); ok {
			// Honor the server's backoff IN FULL: sleep the whole requested
			// interval before retrying so we never poll tighter than retry_after
			// (that tight-loop is exactly what burned the daily quota, #443). The
			// sleep is chunked and ctx-aware so a 24h reset still yields instantly
			// to shutdown. Reset the generic backoff -- the server is the
			// authority here.
			wait := rle.Wait(time.Now())
			if wait <= 0 {
				wait = backoff
			}
			backoff = connectBackoffInitial
			logf("%s rate limited (limit=%d); honoring server backoff of %s before retry: %v",
				label, rle.Limit, wait, err)
			if !sleepUntilCtx(ctx, time.Now().Add(wait)) {
				return ctx.Err()
			}
			continue
		}

		// Generic transient failure: exponential backoff with jitter.
		sleep := jitter(backoff)
		logf("%s connect failed (attempt %d), retrying in %s: %v", label, attempt, sleep, err)
		backoff *= 2
		if backoff > connectBackoffMax {
			backoff = connectBackoffMax
		}
		if !backoffSleep(ctx, sleep) {
			return ctx.Err()
		}
	}
}

// sleepUntilCtx sleeps until deadline, waking in bounded chunks so it stays
// responsive to ctx cancellation even for very long waits (e.g. a 24h 429
// reset). Returns true if the deadline was reached, false if ctx was cancelled.
func sleepUntilCtx(ctx context.Context, deadline time.Time) bool {
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ctx.Err() == nil
		}
		chunk := remaining
		if chunk > connectRateLimitChunk {
			chunk = connectRateLimitChunk
		}
		if !sleepCtx(ctx, chunk) {
			return false
		}
	}
}

// jitter returns d perturbed by +/-20% to avoid a thundering herd of nodes
// retrying in lockstep after a shared backend blip.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	delta := float64(d) * 0.2
	return time.Duration(float64(d) - delta + rand.Float64()*2*delta)
}

// backoffSleep is the retry loop's sleep, indirected through a var so a test can
// observe the durations the loop ASKS for instead of measuring wall-clock gaps.
// Timing-based assertions on a loaded CI box are flaky in the direction that
// hides a regression: an overloaded machine overshoots a short sleep enough to
// look like a long one, so a hot loop can pass. Defaults to sleepCtx.
var backoffSleep = sleepCtx

// sleepCtx sleeps for d or until ctx is cancelled. Returns true if the full
// sleep elapsed, false if the context was cancelled first (so backoff loops
// stay immediately responsive to SIGTERM / graceful shutdown).
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// workSessionMode is the session mode `citadel work` (and the citadel-worker
// systemd unit) runs as. It is a CONSTANT Worker, never derived from the
// persisted session.yaml mode. The persisted Presence mode is only the
// bare-`citadel` dispatch default (cmd/bare_dispatch.go); deriving work's mode
// from it would make a stock authkey node -- whose `citadel init --authkey`
// persists Presence -- come up presence-only under a unit literally named
// citadel-worker and serve zero jobs, with no non-destructive escape hatch
// (Presence persists until `citadel logout` + re-enroll, which drops the mesh
// identity). Enrollment (`citadel init`) owns session.yaml; `citadel work`
// never reads or initializes it.
const workSessionMode = nodesession.Worker

// connectControlWorkerBeforeSource ensures a control worker has a live mesh
// identity before either job source can be constructed. The callbacks keep
// startup ordering testable without opening a network connection.
func connectControlWorkerBeforeSource(connect func() bool, identity func() (string, error)) (string, bool, error) {
	if !connect() {
		return "", false, fmt.Errorf("control worker network unavailable; refusing shared queue fallback")
	}
	id, err := identity()
	return id, true, err
}

// verifyWorkNetwork keeps the existing best-effort reconnect policy for full
// workers. Control workers require a true result before identity resolution.
func verifyWorkNetwork(ctx context.Context, deviceConfig *DeviceConfig) bool {
	// Uses the shared stale-state recovery policy, including IP-preserving
	// reconnect. The caller decides whether a failed connection is fatal.
	Log("verifying network connection (state_dir=%s, has_state=%v)...",
		network.GetStateDir(), network.HasState())
	connected, err := network.VerifyOrReconnect(ctx)
	if err != nil && errors.Is(err, network.ErrStaleState) {
		Log("network state is stale after retries, attempting auto-recovery...")
		fmt.Println("   - VPN state is stale, attempting auto-recovery...")

		apiBaseURL := ""
		if deviceConfig != nil {
			apiBaseURL = deviceConfig.APIBaseURL
		}
		if apiBaseURL == "" {
			apiBaseURL = authServiceURL
		}

		result := recoverStaleVPN(ctx, deviceConfig, getWorkHostname(), apiBaseURL, false)
		connected = result.Connected
		if result.Connected {
			if result.IPPreserved {
				Log("VPN reconnected (IP preserved)")
				fmt.Println("   - VPN reconnected (IP preserved)")
			} else {
				Log("VPN reconnected (fresh state, new IP)")
				fmt.Println("   - VPN reconnected (fresh state)")
			}
		} else {
			if result.Err != nil {
				Log("VPN auto-recovery failed: %v", result.Err)
				fmt.Fprintf(os.Stderr, "   - Warning: VPN auto-recovery failed: %v\n", result.Err)
			}
			Log("VPN connection could not be restored automatically")
			fmt.Fprintln(os.Stderr, "   - Warning: VPN connection could not be restored automatically.")
			fmt.Fprintln(os.Stderr, "     Run 'citadel reconnect' or 'citadel login --authkey <key>' to fix.")
		}
	} else if err != nil {
		connected = false
		Log("network reconnect failed: %v", err)
	} else if connected {
		Log("network connected")
	} else {
		Log("network not configured (no saved state)")
	}
	return connected
}

func runWork(cmd *cobra.Command, args []string) {
	ownServerCommand = "work"
	// #2067: publish the --workspace flag into the process environment before
	// anything else can read it. The status collector's compose workspace
	// injection and the llamacpp model-swap restart read CITADEL_WORKSPACE
	// from the env, never this flag; without the export a node started with
	// --workspace would pass a different (and possibly relative) workspace to
	// those compose paths.
	exportWorkspaceEnv()
	if storageProfileActive() {
		if err := runStorageWork(cmd); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}
	// The hpc profile (aceteam#12715) has its own entry point built from a
	// positive list of parts; nothing below this line runs under it.
	if hpcProfileActive() {
		runHPCWork(cmd, args)
		return
	}
	if set := hpcFlagsOutsideProfile(cmd.Flags()); len(set) > 0 {
		fmt.Fprintf(os.Stderr, "Error: %s only apply with --profile hpc.\n", strings.Join(set, ", "))
		os.Exit(2)
	}
	// citadel#853: --node-dir/CITADEL_NODE_DIR redirects manifest resolution
	// but NOT the module lockfile (catalog.LockfilePath, still hardcoded to
	// platform.ConfigDir()). liveModuleOps.Install/Uninstall -- the reconcile
	// loop's and MODULE_SET's apply path, both driven from inside this
	// long-running process -- write BOTH. Refusing per-job there would just
	// turn into a silently-dark node (an infinite converge failure that reads
	// like a CLI usage error); fail loudly ONCE at boot instead, before any
	// job source connects.
	if override := resolveNodeDirOverride(); override != "" {
		fmt.Fprintf(os.Stderr, "Error: --node-dir/CITADEL_NODE_DIR (%q) is not supported by 'citadel work'.\n", override)
		fmt.Fprintln(os.Stderr, "  Its reconcile loop and MODULE_SET handler install/uninstall modules by writing")
		fmt.Fprintln(os.Stderr, "  BOTH the node manifest (which the override redirects) AND the module lockfile")
		fmt.Fprintln(os.Stderr, "  (modules.lock, which does not honor the override) -- running under it would")
		fmt.Fprintln(os.Stderr, "  silently split the two. Unset the override to run 'citadel work'; --node-dir")
		fmt.Fprintln(os.Stderr, "  IS supported by 'citadel module stop|start|restart', 'citadel run', and 'citadel stop'.")
		os.Exit(1)
	}
	// Per-user Windows worker (citadel-cli#1867 C3): the launcher and the
	// supervisor exit here, before any node state is touched or the worker lock
	// is taken; the supervised worker continues as a normal worker.
	if handleBackgroundModes() {
		return
	}
	// `citadel work` ALWAYS runs as a worker regardless of the persisted session
	// mode: it never reads or initializes session.yaml here, and never branches
	// to runPresence. Presence is only the bare-`citadel` dispatch default
	// (cmd/bare_dispatch.go). See the workSessionMode const above for why.

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clockMonitor, stopClockMonitor := startClockMonitor(ctx)
	defer stopClockMonitor()

	// Cache index (citadel #682 P2a, docs/design-cache-ownership.md §8):
	// initialize the process-wide store as early as possible, before
	// startManagedServices' boot-time service starts (below, which can reach
	// ensureOllamaModel's #543 native-ollama pull) and well before the job
	// dispatch loop (MODEL_CACHE_PULL/MODEL_CACHE_EVICT). See
	// jobs.InitCacheIndexStore's doc comment for why this is an explicit call
	// rather than an implicit lazy-open default -- this store lives for the whole
	// process, while the control-center worker opens its own after taking the
	// worker lock (aceteam-ai/citadel-cli#2229); every other CLI entry point and
	// every test binary sees a nil store and skips index writes safely.
	jobs.InitCacheIndexStore(filepath.Join(network.GetNodeConfigDir(), cacheindex.FileName), Log)

	// Single-instance guard (issues #443 / #435). Refuse to start a second worker
	// for the same node so a stale duplicate can never run beside the systemd unit.
	// Duplicate workers split job routing non-deterministically, double the
	// control-plane request volume (contributing to the 429 self-DoS in #443), and
	// race on the shared tsnet state dir — the amplifier behind the identity churn.
	// Keyed to the resolved network state dir, so every invocation on this box that
	// converges on the same node identity also converges on the same lock. The lock
	// is an OS advisory lock, released by the kernel on process death, so a crashed
	// worker never blocks its own restart. Skipped with --no-single-instance for
	// intentional side-by-side runs (e.g. a second debug-redis worker in dev).
	// workerLockHeld records whether THIS process holds the single-instance
	// worklock (below). It is the required precondition for
	// ReconcileOrphanedReservations (citadel-cli#832): "any evicted_by_job tag
	// found at startup is orphaned" is only true when exactly one worker can be
	// live for this node, so the reconcile call is gated on this, not run
	// unconditionally. False under --no-single-instance (deliberately allows
	// side-by-side workers) and when the lock could not be acquired for a
	// non-contention reason (line below: "defense in depth, not a hard
	// prerequisite") — both cases where a second live worker cannot be ruled
	// out, so reconciling here would risk a destructive false-positive restore.
	workerLockHeld := false
	var workerLock *worklock.Lock
	if !workNoSingleInstance {
		lock, lockErr := worklock.Acquire(network.GetStateDir(), Version, Log)
		if lockErr != nil {
			var running *worklock.ErrAlreadyRunning
			if errors.As(lockErr, &running) && workSupervisorPID > 0 {
				// Under the per-user supervisor (citadel-cli#1867), another worker
				// already serving this node is the intended outcome, so exit 0 and
				// let the supervisor stop, whatever the holder probe says (on
				// Windows a holder from an older build may be unreadable, #1875).
				fmt.Fprintf(os.Stderr, "Another citadel worker already serves this node (lock %s, PID %d); the background supervisor will stop.\n", running.Path, running.PID)
				os.Exit(0)
			}
			if errors.As(lockErr, &running) {
				// An ErrAlreadyRunning means the OS advisory lock is CONTENDED — a
				// live process genuinely holds it (the kernel frees flock on death).
				// Confirm it is a live *citadel* worker via IsHeld (flock-contended +
				// live citadel PID, the same gate Acquire refuses on) before treating
				// this as a benign duplicate, so a rare "flock held by something else"
				// case is never mistaken for "a worker is serving this node".
				liveHolder, _ := worklock.IsHeld(network.GetStateDir())
				action := decideAlreadyRunning(stdoutIsTTY(), workAttach, workNoAttach)
				if liveHolder && action != actionStrictRefuse {
					// Discover-and-attach (issue #524): render the running worker's
					// status on a TTY, else a concise no-op notice (issue #736). ONE
					// worker IS serving this node, so this invocation is a no-op: exit
					// 0. A duplicate Restart=on-failure unit therefore settles to
					// inactive(dead) instead of crash-looping forever (the #736 bug).
					if action == actionBanner {
						renderWorkAttach(network.GetStateDir(), running)
					} else {
						// stderr (not stdout like the banner): this path is the
						// non-interactive/systemd default, and a diagnostic notice
						// belongs on stderr so journald records it as a log line.
						fmt.Fprintln(os.Stderr, noOpAlreadyRunningMessage(running))
					}
					os.Exit(0)
				}
				// Strict refusal (opt-in --no-attach) or a non-live holder: keep the
				// visible non-zero refusal so a genuinely-wrong double-start still
				// fails loudly and a "should be running but isn't" case is never masked.
				fmt.Fprintf(os.Stderr, "Error: %v\n", running)
				fmt.Fprintln(os.Stderr, "\nAnother 'citadel work' is already serving this node.")
				fmt.Fprintln(os.Stderr, "Stop it first (e.g. 'systemctl --user stop citadel' or kill the PID above),")
				fmt.Fprintln(os.Stderr, "or pass --no-single-instance to run a second worker intentionally.")
				// Reached only for the strict --no-attach refusal or a non-live holder;
				// both are a visible failure (exit 1), never the benign no-op exit 0.
				os.Exit(1)
			}
			// Non-contention lock error (e.g. unwritable dir): warn but do not block
			// the worker — the guard is defense in depth, not a hard prerequisite.
			fmt.Fprintf(os.Stderr, "   - Warning: could not acquire single-instance lock: %v\n", lockErr)
		} else {
			Log("acquired single-instance worker lock (%s)", lock.Path())
			defer lock.Release()
			workerLock = lock
			workerLockHeld = true
		}
	}
	// Before any service start: a public workspace starts only in the process
	// that owns its egress guard.
	if workerLockHeld {
		nodeWorkspaceEgress.enable(ctx)
	}

	// Managed services this worker started (populated by the async startup
	// goroutine below, read by the shutdown hook). Guarded by a mutex because
	// the signal handler may fire while the startup goroutine is still filling
	// it in — we only ever want to tear down services we actually launched.
	var (
		startedServicesMu sync.Mutex
		startedServices   []startedService
	)
	recordStartedServices := func(svcs []startedService) {
		startedServicesMu.Lock()
		startedServices = append(startedServices, svcs...)
		startedServicesMu.Unlock()
	}
	teardownStartedServices := func() {
		startedServicesMu.Lock()
		svcs := startedServices
		startedServices = nil
		startedServicesMu.Unlock()
		stopManagedServices(svcs)
	}
	// Tear down managed services on any exit path (signal handler below also
	// invokes this before the watchdog fires; the second call is a no-op because
	// the slice is drained on first use).
	defer teardownStartedServices()

	// Apply --no-gateway / --no-terminal overrides (take precedence over defaults)
	if workNoGateway {
		workGateway = false
	}
	if workNoTerminal {
		workTerminal = false
	}

	// Surface the citadel#753 gap locally: a sensitive surface (console/
	// desktop/files) enabled with no node passcode set fails closed (access
	// denied) rather than opening, but doctor/heartbeat stay green because the
	// probe path is exempt from the passcode gate -- the only prior signal was
	// a single node log line per rejected connection. One line at startup, not
	// buried per-connection, so an operator who enabled a surface without also
	// setting a passcode sees it immediately.
	// Capture the permission set used for construction-time gates once. The
	// heartbeat reports this separately from the live persisted intent so the
	// control plane never calls a restart-bound change applied prematurely.
	stopPermissionExpiryMonitor := startPermissionExpiryMonitor(ctx, nodePermissionsDir())
	defer stopPermissionExpiryMonitor()
	workAppliedPermissions := loadNodePermissions()
	if warning := sensitiveCapabilityPasscodeWarning(workAppliedPermissions); warning != "" {
		fmt.Fprintln(os.Stderr, warning)
	}

	// Re-adopt co-browse sessions that survived a restart by exec (citadel-cli#1546)
	// before anything can sweep them; sessions that fail verification are reaped.
	// StartManagedCobrowse marks this process as the managed worker first, because
	// recovery decides on that mark whether to re-adopt a dead owner's sessions.
	configureBrowserRuntime()
	platform.StartManagedCobrowse()

	// Setup signal handling. The first signal cancels the root context so every
	// subsystem (worker runner, status/terminal/gateway servers, heartbeat,
	// auto-updater, usage syncer) observes cancellation and unwinds. As a
	// bounded safety net (issue #312), a watchdog force-exits if graceful
	// shutdown does not complete within the grace period, and a second signal
	// force-exits immediately — so a misbehaving goroutine can never leave an
	// orphaned node holding the VPN identity or the terminal-server port.
	sigs := make(chan os.Signal, 1)
	// stopsignal also delivers a Windows service Stop/Shutdown request here.
	stopsignal.Notify(sigs)
	defer stopsignal.Stop(sigs)
	go func() {
		<-sigs
		fmt.Println("\n   - Received shutdown signal...")
		// Kill any managed co-browse Chromium so a headed browser does not orphan
		// across worker restarts (the persistent profile keeps logins; only the
		// live process is torn down). No-op when no session was ever started.
		if err := platform.GetCobrowseManager().Stop(); err != nil {
			fmt.Fprintf(os.Stderr, "   - Warning: co-browse browser stop: %v\n", err)
		}
		// Tear down every interactive browser session (issue #793) so no session
		// Chromium or virtual display orphans across a worker restart. No-op when
		// no session was ever started.
		if err := platform.GetCobrowseSessionManager().ShutdownSessions(); err != nil {
			fmt.Fprintf(os.Stderr, "   - Warning: browser session stop: %v\n", err)
		}
		// Cancel first so the async service-startup goroutine stops launching any
		// further services.
		cancel()
		// Arm the watchdog BEFORE tearing down managed services. Service teardown
		// shells out to `docker compose down` (potentially several times) and a
		// wedged docker daemon could hang this handler; the watchdog (second
		// signal + grace-period force-exit, issue #312) must already be running so
		// a stuck teardown can never leave an orphaned node holding the VPN
		// identity or the terminal-server port.
		go func() {
			select {
			case <-sigs:
				fmt.Fprintln(os.Stderr, "   - Second signal received; force-exiting")
				os.Exit(1)
			case <-time.After(shutdownGracePeriod):
				fmt.Fprintf(os.Stderr, "   - Shutdown did not complete within %s; force-exiting\n", shutdownGracePeriod)
				os.Exit(1)
			}
		}()
		// Tear down the services we started. Like co-browse, this stops the
		// containers/processes we spawned but preserves their data (no `-v`), and
		// only touches services this worker launched.
		teardownStartedServices()
	}()

	// Note: Update check is now handled by root.go's PersistentPreRun

	// Keep the machine awake while serving the Fabric, but only when the
	// operator has opted in (keep_awake_on_ac) and only on AC power. The
	// monitor holds a process-scoped OS sleep assertion that is released on
	// battery and on exit, so we never override the user's power policy without
	// consent or leave the machine permanently un-sleepable. Default is OFF.
	keepAwake := config.LoadKeepAwake(platform.ConfigDir())
	keepAwakeMonitor := power.NewMonitor(
		keepAwake.KeepAwakeOnAC,
		power.WithTransitionHook(func(active bool, src power.Source) {
			if active {
				fmt.Printf("   - Keep-awake: on (%s)\n", src)
			} else {
				fmt.Printf("   - Keep-awake: off (%s)\n", src)
			}
		}),
	)
	go keepAwakeMonitor.Run(ctx)
	// Release the assertion synchronously on shutdown, before runWork returns,
	// so the OS inhibitor process is never orphaned past Citadel's lifetime.
	defer keepAwakeMonitor.Stop()

	// Re-materialize managed systemd unit files so unit-template changes in this
	// binary (e.g. the #444 crash-restart-storm hardening) reach nodes deployed
	// by an older binary. The primary upgrade path (auto-update re-exec) swaps
	// the binary in place and never re-runs install.sh, so the on-disk unit would
	// otherwise keep the old 10s-restart-storm policy forever. This is the unit
	// analogue of the compose refresh below (#426). Idempotent: a unit already
	// carrying the hardening is left untouched with no daemon-reload churn. We do
	// NOT restart the worker here -- the new policy applies on the next restart.
	if rewritten, err := service.RematerializeManagedUnits(func(format string, args ...any) {
		Log(format, args...)
	}); err != nil {
		Log("unit-refresh: sweep error: %v", err)
	} else if len(rewritten) > 0 {
		Log("unit-refresh: refreshed managed units: %s", strings.Join(rewritten, ", "))
	}

	// Refresh citadel-owned embedded compose files from the binary's templates
	// when the version changed since this node last materialized them (#426).
	// Must run BEFORE startManagedServices so the fresh templates (host-port fix
	// etc.) are what compose brings up. Version-gated => a cheap no-op on an
	// unchanged boot. Skipped entirely with --no-services.
	if !workNoServices {
		if _, configDir, err := findAndReadManifest(); err == nil {
			refreshManagedComposeFiles(configDir)
		}
	}

	// Start managed services from the manifest (unless --no-services is set).
	//
	// Job serving is the node's core reason to exist and must never be gated on
	// optional heavy services (e.g. vLLM pulling an image or loading a model onto
	// the GPU). By default we launch services in a background goroutine and press
	// on to VPN connect + job-stream subscription immediately, so the node comes
	// online and serves jobs while services are still warming up (issue #384).
	// Per-service status is surfaced by the status collector, which polls actual
	// container state, so a slow or failed service simply reports as not-running
	// rather than blocking startup. Use --wait-services to restore the old
	// blocking behavior (subscribe only after every service is up).
	switch {
	case workNoServices:
		// Skip service startup entirely.
	case workWaitServices:
		recordStartedServices(startManagedServices(ctx))
		reconcileInstalledWebUI(ctx)
	default:
		go func() {
			recordStartedServices(startManagedServices(ctx))
			reconcileInstalledWebUI(ctx)
		}()
	}

	// Resolve node capabilities early (used for queue routing and heartbeat)
	var nodeCaps *capabilities.NodeCapabilities
	workManifest, workConfigDir, _ := findAndReadManifest()
	if workManifest != nil && workManifest.Capabilities != nil {
		nodeCaps = manifestToNodeCapabilities(workManifest.Capabilities)
		fmt.Println("   - Capabilities: loaded from manifest")
	} else {
		nodeCaps = capabilities.DetectNodeCapabilities()
		fmt.Println("   - Capabilities: auto-detected")
	}
	if nodeCaps != nil && nodeCaps.GPU != nil && len(nodeCaps.GPU.Devices) > 0 {
		fmt.Printf("   - GPUs: %d detected", nodeCaps.GPU.Count)
		fmt.Printf(" (%s", nodeCaps.GPU.Devices[0].Name)
		if nodeCaps.GPU.Devices[0].VRAMTag != "" {
			fmt.Printf(", %s", strings.ToUpper(nodeCaps.GPU.Devices[0].VRAMTag))
		}
		fmt.Printf(")\n")
	}
	if len(nodeCaps.Engines) > 0 {
		fmt.Printf("   - Engines: %s\n", strings.Join(nodeCaps.Engines, ", "))
	}
	if len(nodeCaps.Tags) > 0 {
		Debug("capability tags: %v", nodeCaps.Tags)
	}

	// Job-scoped GPU reservation primitive (citadel-cli#832, extends #577).
	// reservationHandler backs both the crash-recovery reconcile below and the
	// heartbeat's GPUReservations field (reservationsFn, wired at the collector
	// construction sites further down). Built unconditionally (cheap: it holds
	// no live resources until a method is called) so the later heartbeat
	// closure always has something to call, even when workConfigDir is empty.
	reservationHandler := jobs.NewServiceHandlerWithWorkspace(workConfigDir, resolveWorkspaceDir())
	var containerSessionsFn func() []declaredsession.SessionReport
	if workConfigDir != "" {
		// Restore anything still tagged evicted_by_job from a previous process
		// invocation that crashed or was killed before releasing it (#832's
		// crash-safety leg). Gated on workerLockHeld -- now also held by the
		// control-center TUI's job consumer -- and by the durable fine-tune
		// safety hold check inside ReconcileOrphanedReservations. A trainer
		// container may outlive its worker process, so a free worklock alone
		// does not prove its reservation is orphaned.
		//
		// NOTE: this does NOT run before startManagedServices' async goroutine
		// (started above, in the default: branch of the switch a few dozen
		// lines up) -- that goroutine is already running by the time control
		// reaches here, so the two race on the same citadel.yaml in the general
		// case (only --wait-services makes startManagedServices synchronous and
		// therefore ordered before this). The reason a race here is benign
		// rather than a double-start hazard: an orphaned reservation's tagged
		// service carries desired_status: stopped, so serviceStartDisabled makes
		// startManagedServices SKIP it regardless of ordering, and
		// ReconcileOrphanedReservations' own restart (via Release) short-circuits
		// on an already-running service. Do not read "run before" as an actual
		// ordering guarantee if you touch this again.
		if workerLockHeld {
			reconcileCtx := jobs.JobContext{LogFn: func(_ string, msg string) { Log("%s", msg) }}
			if restored, err := reconcileStartupReservations(reservationHandler, reconcileCtx, workerLockHeld); err != nil {
				fmt.Fprintf(os.Stderr, "   - Warning: reservation reconcile: %v\n", err)
			} else if len(restored) > 0 {
				fmt.Printf("   - Restored %d service(s) from an orphaned GPU reservation: %s\n", len(restored), strings.Join(restored, ", "))
			}
		} else {
			Debug("skipping reservation reconcile: this process does not hold the single-instance worker lock")
		}
		// Wake declared container sessions a reboot interrupted (#1533). Same
		// single-worker precondition: two workers must not race one wake.
		if workerLockHeld {
			containerSessionsFn = reconcileContainerSessions(network.GetNodeConfigDir())
		}

		// Default-serve reconcile (citadel-cli#628, appliance-mode opt-in):
		// on a truly blank GPU node with default-serve opted in, auto-serve a
		// VRAM-sized model exactly once, ever. See cmd/default_serve.go for
		// the full gate (opt-in precedence, GPU present, blank node,
		// once-ever marker) and safety contract (never pins, never
		// preempts, fails open -- marks-and-moves-on -- on error). Gated on
		// workerLockHeld for the same single-live-worker reason the
		// reservation reconcile above is: this can mutate citadel.yaml and
		// start a container, so a second concurrent process racing it could
		// double-start a service or race the completion marker write.
		// A fine-tune hold can make reservation reconcile fail above; this
		// call still reaches runDefaultServeReconcile, whose own shared
		// reservation-lock/hold gate defers before any probe or once-marker
		// mutation until verified trainer cleanup clears that hold.
		// Deliberately NOT run from `citadel init` -- see default_serve.go's
		// package doc for why this belongs at `citadel work` startup.
		if workerLockHeld {
			runDefaultServeReconcile(workManifest, network.GetNodeConfigDir(), realDefaultServeDeps(reservationHandler))
		} else {
			Debug("skipping default-serve reconcile: this process does not hold the single-instance worker lock")
		}
	}

	// Host-process declared sessions (#1177). Same single-worker precondition,
	// but independent of a service manifest: a node may only host sessions.
	var declaredSessionsFn func() *declaredsession.Report
	if workerLockHeld {
		// Container sessions (#1165) are reported in the same block.
		declaredSessionsFn = mergeDeclaredReports(startDeclaredReconciler(ctx, network.GetNodeConfigDir()), containerSessionsFn)
	}

	// Pairing-display manager (citadel #659 P0): render a platform-pushed
	// node:exec pairing code on this node's active text console. Configure
	// the machine-convergent state dir (network.GetNodeConfigDir(), the same
	// dir #845's device config and #726's heartbeat marker use) so the crash
	// marker survives a restart-in-place, then reconcile any stale code left
	// by a previous crashed/killed process BEFORE job consumption begins
	// (design doc §12) -- mirroring the reservation reconcile above, but
	// deliberately NOT gated on workerLockHeld: an unclaimed marker is
	// harmless to clear even if a second process is somehow live (worst case,
	// one extra clear-screen on a getty), unlike a reservation restart which
	// can duplicate a running container.
	pairingdisplay.Configure(network.GetNodeConfigDir())
	pairingdisplay.Get().SetLogFunc(Debug)
	if pairingdisplay.Get().ReconcileStale() {
		Debug("cleared a stale pairing-code display left by a previous process")
	}
	defer pairingdisplay.Get().Shutdown()

	// Cache index backfill scan (citadel #682 P2a, design doc §8.5):
	// reconciles existing on-disk services.EngineCacheDirs contents into
	// cache-index.json, right beside ReconcileOrphanedReservations above --
	// the SAME single-live-worker precondition applies here, because the
	// scan durably DROPS index entries it does not rediscover on disk
	// (Store.ReconcileScan's staleness cleanup); running it from a second
	// concurrent process could delete entries a sibling process just wrote.
	if workerLockHeld {
		rt := catalog.SelectContainerRuntime()
		scanOpts := cacheindex.ScanOptions{
			LegacyHFHubDir:      jobs.LegacyHFHubDirForScan(),
			RuntimeStorageRoots: cacheindex.RuntimeStorageRoots(rt.EngineBin),
		}
		if err := jobs.CacheIndexStore().ReconcileScan(cacheindex.DefaultCacheRoot(), scanOpts); err != nil {
			fmt.Fprintf(os.Stderr, "   - Warning: cache index backfill scan: %v\n", err)
		}
	} else {
		Debug("skipping cache index backfill scan: this process does not hold the single-instance worker lock")
	}

	// Detect Proxmox hypervisor (host fact, checked regardless of manifest vs auto-detect)
	var proxmoxInfo *platform.ProxmoxInfo
	if pveInfo, err := platform.DetectProxmox(); err == nil && pveInfo.IsInstalled {
		proxmoxInfo = pveInfo
		nodeCaps.Tags = append(nodeCaps.Tags, "hypervisor:proxmox")
		fmt.Printf("   - Hypervisor: Proxmox VE")
		if pveInfo.Version != "" {
			fmt.Printf(" (%s)", pveInfo.Version)
		}
		fmt.Printf("\n")
		if pveInfo.VMCount > 0 || pveInfo.CTCount > 0 {
			fmt.Printf("   - Guests: %d VMs, %d containers\n", pveInfo.VMCount, pveInfo.CTCount)
		}
	}

	// Log macOS developer toolchains (tags already added by DetectNodeCapabilities)
	for _, tag := range nodeCaps.Tags {
		switch {
		case strings.HasPrefix(tag, "tool:xcode:"):
			fmt.Printf("   - Toolchain: Xcode %s\n", strings.TrimPrefix(tag, "tool:xcode:"))
		case tag == "tool:xcode":
			// Only log if there's no versioned tag (avoid duplicate)
			hasVersion := false
			for _, t := range nodeCaps.Tags {
				if strings.HasPrefix(t, "tool:xcode:") {
					hasVersion = true
					break
				}
			}
			if !hasVersion {
				fmt.Println("   - Toolchain: Xcode")
			}
		case tag == "tool:android-sdk":
			fmt.Println("   - Toolchain: Android SDK")
		}
	}

	// Convert capabilities to status types for heartbeat
	var statusCaps *status.NodeCapabilities
	if nodeCaps != nil {
		statusCaps = &status.NodeCapabilities{
			Engines: nodeCaps.Engines,
			Tags:    nodeCaps.Tags,
		}
		if nodeCaps.GPU != nil {
			for _, dev := range nodeCaps.GPU.Devices {
				statusCaps.GPUs = append(statusCaps.GPUs, status.GPUCapability{
					Name:    dev.Name,
					VRAMMb:  dev.VRAMMb,
					Tag:     dev.Tag,
					VRAMTag: dev.VRAMTag,
				})
			}
		}
		if proxmoxInfo != nil {
			statusCaps.Hypervisor = &status.HypervisorInfo{
				Type:      "proxmox",
				Version:   proxmoxInfo.Version,
				NodeName:  proxmoxInfo.NodeName,
				NodeCount: proxmoxInfo.NodeCount,
				VMCount:   proxmoxInfo.VMCount,
				CTCount:   proxmoxInfo.CTCount,
			}
		}
	}

	// Resolve job source: API mode (device_api_token) vs direct Redis (legacy)
	Debug("resolving job source mode...")

	// Load device config from file
	deviceConfig := getDeviceConfigFromFile()
	// Keep persisted identity separate from worker-config queue fallbacks.
	localControlOrgID := ""
	if deviceConfig != nil {
		localControlOrgID = deviceConfig.OrgID
	}
	role, roleErr := resolveWorkerRole(deviceConfig, workRole)
	if roleErr != nil {
		fmt.Fprintln(os.Stderr, "Error:", roleErr)
		os.Exit(2)
	}
	// Control sources require a per-node queue. Bring up the network first so
	// the identity lookup sees the live node ID, then refuse if it is absent.
	// Full workers retain their later best-effort network verification.
	connected := false
	controlNodeID := ""
	if role == config.WorkerRoleControl {
		controlNodeID, connected, roleErr = connectControlWorkerBeforeSource(
			func() bool { return verifyWorkNetwork(ctx, deviceConfig) },
			func() (string, error) { return controlWorkerIdentity(ctx, role, deviceConfig) },
		)
	}
	if roleErr != nil {
		fmt.Fprintln(os.Stderr, "Error:", roleErr)
		os.Exit(1)
	}
	Log("worker role: %s (startup policy; role changes require a worker restart)", role)
	fmt.Printf("   - Worker role: %s (changes require restart)\n", role)
	if deviceConfig != nil {
		Debug("config loaded: device_api_token present=%t, api_base_url present=%t, redis_url present=%t",
			deviceConfig.DeviceAPIToken != "",
			deviceConfig.APIBaseURL != "",
			deviceConfig.RedisURL != "")
	} else {
		Debug("config file not found or empty")
	}

	// Resolve the consumer group ONCE, before either job source is built, so
	// the group the sources consume as and the group reported in worker
	// identity/heartbeat cannot drift (issue #1591). Without --group both
	// sources default to the shared "citadel-workers" group, which is the
	// contract the platform's job-result assignment keys on; per-node groups
	// are intentionally not used because the sources are constructed before a
	// late resolution could be applied.
	workGroup = resolveWorkConsumerGroup(workGroup)
	Debug("consumer group: %s", workGroup)

	// Check for API mode: device_api_token takes precedence (unless forced to direct Redis)
	var source worker.JobSource
	var streamFactory func(job *worker.Job) worker.StreamWriter
	var useAPIMode bool
	var apiSource *worker.APISource               // Keep reference for heartbeat
	var setNodeMeta func(nodeID, nodeName string) // Set after node identity is resolved
	// pubSubTransportFn reports the transport Publish is currently using
	// ("websocket" or "http"). Set only in API mode; nil elsewhere (direct-Redis
	// mode has no such split). Read by the worker-liveness payload so
	// `citadel status` can show a node stuck on the HTTP fallback (issue #723).
	var pubSubTransportFn func() string
	// wsRetryDone closes when the background WebSocket connect retry finishes.
	// Post-connect wiring that runs LATER in startup (push-wake) waits on it so a
	// late connect still gets armed. nil outside API mode.
	var wsRetryDone <-chan struct{}
	// nodeSwapManager is the model-hotswap swap manager (citadel-cli#632),
	// constructed later inside buildNodeJobHandlers (nil under the break-glass
	// disable or with no config dir). It is an atomic.Pointer, NOT a plain var
	// like pubSubTransportFn above: the status/heartbeat publisher goroutines
	// (Redis status publisher, API status publisher, the /status HTTP server)
	// are all started EARLIER in this function and read this value via
	// swapStatsFn's closure from their own goroutines, while the single Store
	// below happens later on the main goroutine at the buildNodeJobHandlers call
	// site — an unsynchronized plain var would be a genuine data race between
	// that write and those concurrent reads (citadel-cli#717 review). A plain
	// var IS safe for pubSubTransportFn because that one is assigned before any
	// reader goroutine starts; this one is not, so it needs its own
	// synchronization instead of relying on assignment order.
	var nodeSwapManager atomic.Pointer[worker.SwapManager]
	// nodeAutoUpdateReport caches the heartbeat auto_update snapshot
	// (citadel-cli#1134) behind an atomic pointer so the status-publisher
	// goroutines read it with no disk or release-lookup op. It is created HERE,
	// before any publisher starts, and seeded once below; the periodic updater
	// refreshes it to "periodic" mode via autoUpdateRuntime.refresh (passed at
	// the runWorkerWithAutoUpdater call site), while a process that runs no
	// updater leaves it at the seeded "unavailable" snapshot. Unlike
	// nodeSwapManager it needs no atomic.Pointer wrapper of its own — ReportCache
	// already stores its snapshot atomically, and the value itself is assigned
	// here before any reader goroutine starts.
	nodeAutoUpdateReport := &update.ReportCache{}
	autoUpdateReportFn := func() *status.AutoUpdateReport {
		return autoUpdateReportFrom(nodeAutoUpdateReport.Load())
	}
	// Reconcile a persisted restart-pending outcome with the compiled running
	// version (clears it only when they now match), then seed the cache. Both
	// are best-effort: telemetry must never interrupt or delay the worker.
	_ = update.ReconcilePendingOnStartup(time.Now(), Version)
	nodeAutoUpdateReport.Store(buildAutoUpdateSnapshot(workAutoUpdatePolicyInputs(), "unavailable", update.InspectSelfUpdateCapability()))
	// nodeReconcileHealth is the desired-state PULL reconcile loop's
	// full-wipe-guard HealthTracker (citadel-cli#742), same atomic-pointer
	// reasoning as nodeSwapManager above: the status-publisher goroutines that
	// read it via reconcileHealthFn's closure are already running by the time
	// the reconcile loop (and its Health tracker) is constructed further down,
	// so an unsynchronized plain var would race that later Store.
	var nodeReconcileHealth atomic.Pointer[reconcile.HealthTracker]
	// The job runner is created after the status callback starts the pull loop.
	// Keep its nudge target behind the same atomic publication boundary.
	var nodeReconcileLoop atomic.Pointer[reconcile.Loop]
	// nodeRunner is the worker Runner (citadel-cli#908), constructed much later
	// in this function (after the collector and status-publisher goroutines are
	// already running). Same atomic-pointer reasoning as nodeSwapManager above:
	// laneActivityFn's closure reads it from those already-running publisher
	// goroutines while the single Store below happens later on the main
	// goroutine, so an unsynchronized plain var would be a genuine data race.
	var nodeRunner atomic.Pointer[worker.Runner]
	var agentIntake agentIntakeFence
	// cacheGCReconciler is P5 disk-pressure GC (citadel #682 P5, design doc
	// §10), constructed later (inside the `if workRedisStatus` block,
	// alongside autoStop/cacheIndexMarkUsedReconciler) -- nil when
	// jobs.CacheGCEnabled() is false. Same atomic-pointer reasoning as
	// nodeSwapManager above: cacheReportFn's closure (below, read by the
	// already-running status-publisher goroutines) needs to observe
	// whichever reconciler ends up constructed, including nil, without
	// racing that later Store.
	var cacheGCReconciler atomic.Pointer[jobs.CacheGCReconciler]
	// inferenceQueueReconciler watches for a serving-engine transition and
	// self-subscribes the inference queue once one appears, so a node that
	// boots with no engine does not need a restart to serve inference once one
	// starts (citadel #612). Wired for both API and direct-Redis workers so
	// inference queues track the live serving state on every node. Registered
	// as an OnStatus observer once the heartbeat publisher exists.
	var inferenceQueueReconciler *worker.InferenceQueueReconciler

	// Live worker introspection state for the out-of-band control path
	// (issue #236). Created here so the same pointer is shared by the runner
	// (job counts, poll time) and the status server's /agent/* endpoints, which
	// answer over the tsnet mesh even when Redis job consumption is broken.
	workerState := worker.NewWorkerState()
	var queueMarkerMu sync.Mutex
	workerState.SetQueueObserver(func(_ []string) {
		queueMarkerMu.Lock()
		defer queueMarkerMu.Unlock()
		// Read inside the write lock: concurrent queue updates cannot finish
		// with an older snapshot on disk.
		if err := writeWorkerQueueMarker(network.GetNodeConfigDir(), os.Getpid(), workerState.Snapshot().Queues); err != nil {
			Debug("worker queue snapshot unavailable: %v", err)
		}
	})
	var platformRedials []func()

	if workRedisURL == "" && deviceConfig != nil && deviceConfig.DeviceAPIToken != "" {
		// API mode: use secure HTTP API instead of direct Redis.
		Debug("using API mode (device_api_token found)")
		useAPIMode = true

		apiBaseURL := deviceConfig.APIBaseURL
		if apiBaseURL == "" {
			apiBaseURL = authServiceURL // Default to auth service URL
		}
		Debug("API base URL: %s", apiBaseURL)

		// Resolve the boot-time queue set: cpu-general base + the
		// FetchWorkerConfig-assigned workQueue + the per-org shellQueue +
		// inference queues. Shared with the Control Center's worker path
		// (runTUIWorker, cmd/controlcenter.go) via resolveWorkerQueues
		// (citadel-cli#839) so the two entry points cannot drift apart on
		// which queues an equivalent node ends up consuming.
		//
		// Inference-capable nodes must also consume the GPU inference queues. In
		// API mode the server's worker-config returns only the CPU base queue
		// today (#6315), so platform inference dispatched to jobs:v1:gpu-general
		// (+ gpu tag queues) with a target_node would never reach this node.
		// Self-subscribe from locally-detected capabilities, mirroring
		// direct-Redis mode. Additive to whatever worker-config returned.
		//
		// A GPU node subscribes to gpu-general + its tag queues. A node with NO
		// discrete GPU but a running serving engine (the Apple Silicon + native
		// ollama case) also subscribes to gpu-general so a target_node-pinned
		// inference job arrives instead of timing out (citadel-cli#606 /
		// aceteam#6634). Serving is detected live (native + docker engines) so it
		// works for a natively run ollama, which the docker-only Engines snapshot
		// misses. A node serving nothing adds nothing.
		serving := false
		if role != config.WorkerRoleControl {
			serving = nodeIsServingModels(ctx)
		}
		queueResult := resolveWorkerQueues(ctx, workerQueueParams{
			Role:       role,
			NodeID:     controlNodeID,
			APIBaseURL: apiBaseURL,
			Token:      deviceConfig.DeviceAPIToken,
			WorkQueue:  workQueue,
			OrgID:      deviceConfig.OrgID,
			NodeCaps:   nodeCaps,
			Serving:    serving,
			DebugFn:    Debug,
		})
		if queueResult.Err != nil {
			fmt.Fprintln(os.Stderr, "Error:", queueResult.Err)
			os.Exit(1)
		}
		workQueue = queueResult.WorkQueue
		deviceConfig.OrgID = queueResult.OrgID
		apiQueueNames := queueResult.Queues

		apiSource = worker.NewAPISource(worker.APISourceConfig{
			PinnedQueue:      controlPinnedQueue(role, apiQueueNames),
			BaseURL:          apiBaseURL,
			Token:            deviceConfig.DeviceAPIToken,
			QueueNames:       apiQueueNames,
			ConsumerGroup:    workGroup,
			BlockMs:          workPollMs,
			MaxAttempts:      workMaxRetries,
			DebugFunc:        Debug,
			PlatformObserver: workerState.ObservePlatform,
			// Route the source's info logs (subscribed queues, consumer group,
			// per-node AddQueue) through Log() so they land in latest.log. The
			// default sink is stdout, which the worker's log file does not
			// capture -- masking whether the per-node shell stream was actually
			// subscribed during a live node-routing test (issue #3924).
			LogFn: func(_ string, msg string) { Log("%s", msg) },
		})

		// Reconcile the full inference set on every heartbeat: join after an
		// engine starts, leave after the last one stops. The API-assigned work
		// queue participates if it is itself an inference queue.
		if desired := desiredWorkerInferenceQueues(nodeCaps, workQueue); role != config.WorkerRoleControl && len(desired) > 0 {
			inferenceQueueReconciler = worker.NewInferenceQueueReconciler(
				desired,
				nodeIsServingModels,
				func(_ context.Context, queue string) error {
					apiSource.AddQueue(queue) // APISource creates its consumer group lazily; no error to surface
					workerState.SetQueues(apiSource.QueueNames())
					return nil
				},
			)
			inferenceQueueReconciler.SetSubscribed(serving && len(queueResult.Missing) == 0)
			inferenceQueueReconciler.RemoveQueue = func(_ context.Context, queue string) error {
				if err := apiSource.RemoveQueue(queue); err != nil {
					return err
				}
				workerState.SetQueues(apiSource.QueueNames())
				return nil
			}
		}

		// Connect early so client is available for heartbeat.
		//
		// A failed control-plane connect is expected and recoverable (auth blip,
		// mesh churn, backend deploy, rate limit), NOT fatal. Exiting here would
		// let systemd relaunch us every ~10s; each restart re-pings the same
		// endpoint, and if it is rate limited (HTTP 429) that restart storm burns
		// the node's daily Redis-API quota and hard-locks it for ~24h -- the node
		// self-DoSes (issue #443). Instead retry IN-PROCESS with exponential
		// backoff + jitter, honoring any 429 retry_after/reset_at, and stay
		// responsive to shutdown via ctx.
		if err := connectWithBackoff(ctx, apiSource); err != nil {
			// The only way this returns an error is context cancellation
			// (SIGTERM / graceful shutdown), which is a clean exit, not a crash.
			Log("worker connect aborted: %v", err)
			return
		}

		// Enable WebSocket for real-time pub/sub (heartbeat, streaming responses).
		//
		// A failed connect here is NOT terminal: it retries in the background
		// with the same backoff/jitter/429 treatment as the control-plane
		// connect above. Before that, one unlucky attempt during a control-plane
		// blip left pub/sub on the (broken) HTTP fallback for the whole process
		// lifetime, with only a Debug line to show for it (issue #723).
		apiClient := apiSource.Client()
		platformRedials = append(platformRedials, apiClient.RedialPlatformConnections)
		wsRetryDone = enableWebSocketWithRetry(ctx, wsConnector{client: apiClient}, workerWSLog)
		pubSubTransportFn = apiClient.PubSubTransport

		source = apiSource
		streamFactory = worker.CreateAPIStreamWriterFactory(ctx, apiSource)
		setNodeMeta = func(nodeID, nodeName string) {
			apiSource.Client().SetNodeMeta(nodeID, nodeName)
		}

		fmt.Println("   - Mode: Redis API (secure)")
		if deviceConfig.UserEmail != "" {
			if deviceConfig.UserName != "" {
				fmt.Printf("   - Account: %s (%s)\n", deviceConfig.UserEmail, deviceConfig.UserName)
			} else {
				fmt.Printf("   - Account: %s\n", deviceConfig.UserEmail)
			}
		}
	} else if workRedisURL != "" || (deviceConfig != nil && deviceConfig.RedisURL != "") {
		// Direct Redis mode: either --debug-redis-url flag or legacy redis_url from config
		if workRedisURL == "" {
			workRedisURL = deviceConfig.RedisURL
			fmt.Fprintln(os.Stderr, "WARNING: Using legacy Redis URL from config. Run 'citadel init' again to upgrade to API mode.")
		} else {
			fmt.Fprintln(os.Stderr, "WARNING: Direct Redis mode is for debugging only. Run 'citadel init' for production use.")
		}
		Debug("using direct Redis mode")
		Debug("Redis URL configured")

		// Resolve queue names. resolveDirectRedisQueues is the authority for the
		// set (explicit --queue vs. the capability-routed base). It ALWAYS
		// includes jobs:v1:cpu-general on the non-explicit path (citadel-cli#1159)
		// so a CPU/TTS node actually consumes unpinned coordinator dispatch, while
		// gating inference queues on a live serving engine.
		var nodeTags []string
		if nodeCaps != nil {
			nodeTags = nodeCaps.Tags
		}

		var manual []capabilities.Capability
		if workQueue == "" && workCapabilities != "" {
			manual = capabilities.ParseTags(workCapabilities)
			for _, c := range manual {
				fmt.Printf("   - Manual tag: %s\n", c.Tag)
			}
		}

		orgID := ""
		if deviceConfig != nil {
			orgID = deviceConfig.OrgID
		}

		serving := role != config.WorkerRoleControl && nodeIsServingModels(ctx)
		queueResult := resolveDirectRedisQueuesForRole(workerQueueParams{Role: role, NodeID: controlNodeID, OrgID: orgID, WorkQueue: workQueue, Serving: serving}, nodeTags, manual)
		if queueResult.Err != nil {
			fmt.Fprintln(os.Stderr, "Error:", queueResult.Err)
			os.Exit(1)
		}
		queueNames := queueResult.Queues
		if orgID != "" {
			Debug("shell queue: %s", shellQueueName(orgID))
		}

		// Create Redis job source
		redisSource := worker.NewRedisSource(worker.RedisSourceConfig{
			PinnedQueue:   controlPinnedQueue(role, queueNames),
			URL:           workRedisURL,
			Password:      workRedisPass,
			QueueName:     workQueue,
			QueueNames:    queueNames,
			ConsumerGroup: workGroup,
			BlockMs:       workPollMs,
			MaxAttempts:   workMaxRetries,
			// Route source info logs (queues, consumer group, per-node AddQueue)
			// to latest.log instead of stdout so subscription activity is
			// visible in the worker log (issue #3924).
			LogFn: func(_ string, msg string) { Log("%s", msg) },
		})
		if role != config.WorkerRoleControl && workQueue == "" {
			desired := directInferenceQueues(nodeTags, manual)
			inferenceQueueReconciler = worker.NewInferenceQueueReconciler(desired, nodeIsServingModels, func(ctx context.Context, queue string) error {
				if err := redisSource.AddQueue(ctx, queue); err != nil {
					return err
				}
				workerState.SetQueues(redisSource.QueueNames())
				return nil
			})
			inferenceQueueReconciler.SetSubscribed(serving)
			inferenceQueueReconciler.RemoveQueue = func(_ context.Context, queue string) error {
				if err := redisSource.RemoveQueue(queue); err != nil {
					return err
				}
				workerState.SetQueues(redisSource.QueueNames())
				return nil
			}
		}
		source = redisSource
		streamFactory = worker.CreateRedisStreamWriterFactory(ctx, redisSource)
		setNodeMeta = func(nodeID, nodeName string) {
			if c := redisSource.Client(); c != nil {
				c.SetNodeMeta(nodeID, nodeName)
			}
		}

		fmt.Println("   - Mode: Direct Redis (debug)")
	} else {
		// Neither API token nor debug Redis URL available
		fmt.Fprintf(os.Stderr, "Error: Node not initialized. Run 'citadel init' first.\n")
		fmt.Fprintf(os.Stderr, "\n")
		fmt.Fprintf(os.Stderr, "  citadel init    Authenticate and connect to the AceTeam Network\n")
		fmt.Fprintf(os.Stderr, "\n")
		fmt.Fprintf(os.Stderr, "For development/debugging, use --debug-redis-url to connect directly.\n")
		os.Exit(1)
	}

	// Log mode for debugging
	_ = useAPIMode

	// Create worker ID
	workerID := fmt.Sprintf("citadel-%s", uuid.New().String()[:8])

	if role != config.WorkerRoleControl {
		connected = verifyWorkNetwork(ctx, deviceConfig)
	}
	// Display only, once after live mesh identity resolution; never on the
	// heartbeat/retry path and never a condition for starting the worker.
	if useAPIMode {
		printDeviceLinkDiagnosticContext(ctx, os.Stderr, deviceConfig)
	}
	// Publish one immutable provider bundle after transport selection, before
	// session control can read it. Heartbeat and optional status consumers below
	// reuse these exact function values; later runner/swap initialization is
	// observed through the existing atomic pointers rather than callback writes.
	sessionProviders := newWorkSessionProviders(workerState, &nodeSwapManager, &nodeRunner, pubSubTransportFn)
	workerLivenessFn, swapStatsFn, laneActivityFn := sessionProviders.Worker, sessionProviders.Swap, sessionProviders.Lanes

	// Publish S2 session status/stop only from the process that owns the
	// single-instance worker lock. The machine-wide TUN socket belongs to
	// ipnserver and must never be replaced by this controller.
	if workerLockHeld && connected && network.Global() != nil && network.Global().Mode() == network.ModeUserspace {
		// Best-effort, matching the egress-relay auto-start precedent ("a failed
		// optional listener must never fail the worker"). Node session control is
		// an observability/control convenience, not a job-serving requirement. A
		// bare `return` here would exit 0 from this void RunE, which systemd
		// Restart=on-failure does NOT restart -- so a failure to bind the
		// auxiliary control socket (realistically EACCES on a root-owned state
		// dir) would silently and permanently stop an otherwise-healthy worker.
		if stopSessionControl, err := startNodeSessionControl(workSessionMode, cancel, sessionProviders); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: node session control unavailable (continuing without it): %v\n", err)
			Log("node session control unavailable (continuing without it): %v", err)
		} else {
			defer stopSessionControl()
		}
	}

	// Get node name and Headscale node ID from network status
	nodeName := workNodeName
	headscaleNodeID := controlNodeID // Non-control workers retain late identity resolution.
	Log("resolving node name...")
	Debug("workNodeName flag: %q", workNodeName)
	Debug("CITADEL_NODE_NAME env: %q", os.Getenv("CITADEL_NODE_NAME"))
	if nodeName == "" {
		nodeName = os.Getenv("CITADEL_NODE_NAME")
	}
	if nodeName == "" {
		// Try to get the actual registered hostname from network status
		// This returns the Headscale-assigned name (e.g., "linux-node-fixture1") not just the requested name
		if netStatus, err := network.GetGlobalStatus(ctx); err == nil && netStatus.Connected && netStatus.Hostname != "" {
			Debug("got hostname from network status: %s", netStatus.Hostname)
			nodeName = netStatus.Hostname
			if netStatus.NodeID != "" {
				headscaleNodeID = netStatus.NodeID
				Debug("got Headscale node ID from network status: %s", headscaleNodeID)
			}
		} else {
			// Fallback to local hostname
			hostname, _ := os.Hostname()
			Debug("using local hostname fallback: %s", hostname)
			nodeName = hostname
		}
	} else {
		// Even with an explicit node name, resolve the Headscale node ID
		headscaleNodeID = network.GetGlobalNodeID(ctx)
		if headscaleNodeID != "" {
			Debug("got Headscale node ID: %s", headscaleNodeID)
		}
	}
	Debug("final node name: %s", nodeName)
	if headscaleNodeID != "" {
		Debug("final Headscale node ID: %s", headscaleNodeID)
	}

	// The Headscale numeric node ID is required to subscribe to this node's
	// per-node shell stream (issues #3914/#3924). Right after a (re)connect the
	// tsnet netmap may not be populated yet, so the single resolution above can
	// return an empty ID even though the node is otherwise online and heartbeats
	// fine (the platform re-resolves the heartbeat by hostname). An empty ID
	// here permanently skips the per-node subscription for the worker's whole
	// lifetime, silently downgrading node-targeted jobs (terminal_exec, code_*,
	// file reads, node attachments) to the shared org stream where a peer node
	// can claim them. Retry a few times with a short backoff to close that
	// startup race before we build the queue list.
	if headscaleNodeID == "" {
		for attempt := 1; attempt <= 5; attempt++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Duration(attempt) * time.Second):
			}
			if id := network.GetGlobalNodeID(ctx); id != "" {
				headscaleNodeID = id
				Debug("resolved Headscale node ID on retry %d: %s", attempt, headscaleNodeID)
				break
			}
			Debug("Headscale node ID still empty on retry %d", attempt)
		}
		if headscaleNodeID == "" {
			Log("Headscale node ID unresolved after retries; node-targeted jobs will fall back to the shared org stream")
			fmt.Fprintln(os.Stderr, "   - Warning: Headscale node ID unresolved after retries; "+
				"node-targeted jobs will fall back to the shared org stream")
		}
	}
	// Log the final registration outcome for post-mortem diagnosis (issue #246).
	if role == config.WorkerRoleControl && headscaleNodeID != controlNodeID {
		fmt.Fprintln(os.Stderr, "Error: control worker identity changed during startup; restart to select the current per-node stream")
		os.Exit(1)
	}
	Log("registered: online=%v node_name=%s headscale_id=%s state_dir=%s",
		connected, nodeName, headscaleNodeID, network.GetStateDir())

	// Persist this node's confirmed identity (#1235) so a later recovery can
	// report an identity churn honestly ("was X") and diagnostics keep the last
	// good registration. Best-effort/non-fatal; written beside (not inside) the
	// network/ state dir, so it survives ClearState.
	if connected && headscaleNodeID != "" {
		meshIP := ""
		if st, statusErr := network.GetGlobalStatus(ctx); statusErr == nil {
			meshIP = st.IPv4
		}
		if err := network.SaveConnectedIdentity(network.IdentityRecord{
			HeadscaleNodeID: headscaleNodeID,
			MeshIP:          meshIP,
			Hostname:        nodeName,
			StableID:        resolveStableNodeID(),
		}); err != nil {
			Debug("failed to persist node identity record: %v", err)
		}
	}

	// Start the background resource-footprint sampler (issue #422). It appends a
	// lightweight per-service + node-level time-series to rotated, DuckDB-queryable
	// CSVs under ~/citadel-node/footprints/, so an idle service hoarding RSS/VRAM
	// leaves a queryable trail (queryable via `citadel footprints`). Cheap by
	// design: one container-stats exec + one GPU read per tick (default 60s), never
	// per-service. Disabled by --no-footprint or CITADEL_FOOTPRINT_INTERVAL<=0.
	startFootprintSampler(ctx, nodeName, workManifest)

	// Start the background node-key renewer (epic #4583). While the node is
	// healthy and online, it refreshes the Headscale node key before it expires,
	// re-authorizing in place with the node's own device token — so a long-lived
	// session never lapses and an ordinary restart re-establishes via the
	// no-authkey reconnect, never hitting the offline authkey-mint 403 path.
	// No-op in direct-Redis mode (no device token) or when disabled.
	startNodeKeyRenewer(ctx, deviceConfig)

	// Start the mesh-session healer (issue #1497). It records the worker's
	// control/map state for `citadel status` and re-dials a session that stays
	// unhealthy past the stale window, with the platform API as a gate. Only
	// the worker holding the single-instance lock runs it. It is stopped and
	// joined before runWork returns, so it never writes the marker after the
	// worker has exited.
	meshHealer := startMeshHealer(ctx, deviceConfig, workerState, useAPIMode, workerLockHeld)
	defer meshHealer.Stop()

	// Set node identity on the stream event publisher for operator attribution.
	// Note: We keep using nodeName (hostname) here rather than the Headscale
	// numeric ID, because the usage/earnings pipeline may key on hostname.
	// The Headscale numeric ID is passed in the heartbeat payload via
	// headscaleNodeId for the Python NodeStatusWorker to use directly.
	if setNodeMeta != nil {
		setNodeMeta(nodeName, nodeName)
		Debug("node meta set: node_id=%s, node_name=%s", nodeName, nodeName)
	}

	// Subscribe to this node's per-node shell stream so node-targeted MCP jobs
	// (terminal_exec, code_*, file reads, node attachments) reach ONLY this node
	// instead of being claimed by a greedy peer on the shared shell stream
	// (issue #3914). Keyed by the Headscale numeric node ID, which matches the
	// platform's fabric_node_status.node_id used for targeting. We still consume
	// the shared shell stream for untargeted work, so this is purely additive and
	// safe for older platform deployments that don't yet route per-node.
	//
	// AddQueue is a Redis-only concept, so it's accessed via an optional
	// interface rather than the JobSource contract (the Nexus HTTP source does
	// not implement it). Done before the run loop starts, so no locking needed.
	if headscaleNodeID != "" {
		perNodeOrgID := ""
		if deviceConfig != nil {
			perNodeOrgID = deviceConfig.OrgID
		}
		if perNodeOrgID == "" {
			if manifest, _, mErr := findAndReadManifest(); mErr == nil && manifest != nil {
				perNodeOrgID = manifest.Node.OrgID
			}
		}
		if perNodeOrgID != "" {
			perNodeQueue := nodeQueueName(perNodeOrgID, headscaleNodeID)
			wakeChannel := nodeWakeChannel(headscaleNodeID)
			switch src := source.(type) {
			case *worker.APISource:
				src.AddQueue(perNodeQueue)
				// Push-wake (issue #7270): drain the per-node stream immediately on a
				// backend nudge instead of on the next ~5s poll. Purely additive — a
				// subscribe failure just leaves this node correctly poll-only.
				if err := src.EnableWake(ctx, wakeChannel); err != nil {
					Debug("per-node push-wake unavailable (poll-only): %v", err)
					// The WebSocket may not be up YET -- its connect retries in
					// the background (#723). Re-arm the wake when it lands;
					// otherwise a node that started during a control-plane blip
					// recovers its heartbeat but stays poll-only for good.
					armWakeAfterWebSocket(ctx, wsRetryDone, src, wakeChannel, workerWSLog)
				}
			case *worker.RedisSource:
				if err := src.AddQueue(ctx, perNodeQueue); err != nil {
					fmt.Fprintf(os.Stderr, "   - Warning: per-node stream subscribe failed: %v\n", err)
				}
				if err := src.EnableWake(ctx, wakeChannel); err != nil {
					Debug("per-node push-wake unavailable (poll-only): %v", err)
				}
			}
			workerState.SetPerNodeQueue(perNodeQueue)
			fmt.Printf("   - Per-node shell stream: %s\n", perNodeQueue)
			Debug("per-node shell stream: %s", perNodeQueue)
		} else {
			fmt.Fprintln(os.Stderr, "   - Warning: per-node shell stream skipped (org id unknown); "+
				"node-targeted jobs will fall back to the shared org stream")
			Debug("per-node shell stream skipped: org id unknown")
		}
	} else {
		fmt.Fprintln(os.Stderr, "   - Warning: per-node shell stream skipped (Headscale node ID "+
			"unavailable); node-targeted jobs will fall back to the shared org stream")
		Debug("per-node shell stream skipped: Headscale node ID unavailable")
	}

	// Subscribe to the org-scoped meeting-notetaker queue when this node can
	// actually run a meeting bot. The backend routes MEETING_JOIN jobs to the
	// per-org tag queue jobs:v1:tag:meeting:org_{org_id} (a security fix rejected
	// the bare cross-org queue), so a node has to consume that exact stream for
	// auto-join dispatch to reach it (aceteam-ai/aceteam#5098).
	//
	// Gated on the node advertising the "meeting" capability tag rather than
	// subscribed unconditionally like the shell stream: a node lacking the
	// audio-capture stack, Chromium, or Xvfb cannot run a meeting bot, so
	// claiming the job would only fail it. The capability detector adds this tag
	// only when that stack is present, and the MEETING_JOIN handler ships behind
	// the same gate, so subscription, capability, and handler activate together.
	// subscribeMeetingQueue is shared by this startup path and the
	// meetingCapReconciler (citadel-cli#1758), which runs it later when the
	// module turns healthy after the boot-time detection.
	// It reports whether the queue is actually subscribed; the reconciler only
	// advertises the tag on success and retries on the next tick otherwise.
	meetingWarn := &warnThrottle{out: func(msg string) { fmt.Fprint(os.Stderr, msg) }, quiet: time.Hour}
	subscribeMeetingQueue := func(ctx context.Context) bool {
		meetingOrgID := ""
		if deviceConfig != nil {
			meetingOrgID = deviceConfig.OrgID
		}
		if meetingOrgID == "" {
			if manifest, _, mErr := findAndReadManifest(); mErr == nil && manifest != nil {
				meetingOrgID = manifest.Node.OrgID
			}
		}
		if meetingOrgID != "" {
			meetingQueue := meetingQueueName(meetingOrgID)
			switch src := source.(type) {
			case *worker.APISource:
				src.AddQueue(meetingQueue)
				workerState.SetQueues(src.QueueNames())
			case *worker.RedisSource:
				if err := src.AddQueue(ctx, meetingQueue); err != nil {
					meetingWarn.warn(time.Now(), fmt.Sprintf("subscribe failed: %v", err),
						fmt.Sprintf("   - Warning: meeting queue subscribe failed: %v\n", err))
					return false
				}
				workerState.SetQueues(src.QueueNames())
			}
			fmt.Printf("   - Meeting notetaker queue: %s\n", meetingQueue)
			Debug("meeting queue: %s", meetingQueue)
			return true
		}
		meetingWarn.warn(time.Now(), "org id unknown",
			"   - Warning: meeting queue skipped (org id unknown); "+
				"meeting auto-join dispatch will not reach this node\n")
		Debug("meeting queue skipped: org id unknown")
		return false
	}
	if role != config.WorkerRoleControl && nodeCaps != nil && hasCapabilityTag(nodeCaps.Tags, "meeting") {
		_ = subscribeMeetingQueue(ctx)
	}

	// Populate the worker introspection state with the resolved identity and
	// the full subscribed queue list (issue #236). This drives /agent/worker-status
	// and the doctor diagnosis below.
	{
		stateOrgID := ""
		if deviceConfig != nil {
			stateOrgID = deviceConfig.OrgID
		}
		// Report the group the source actually consumes as, not a separately
		// resolved value, so identity/heartbeat can never diverge from it
		// (issue #1591).
		consumerGroup := workGroup
		var queues []string
		switch src := source.(type) {
		case *worker.APISource:
			queues = src.QueueNames()
			consumerGroup = src.ConsumerGroup()
		case *worker.RedisSource:
			queues = src.QueueNames()
			consumerGroup = src.ConsumerGroup()
		}
		workerState.SetIdentity(workerID, source.Name(), consumerGroup, headscaleNodeID, stateOrgID)
		workerState.SetQueues(queues)
	}

	// Open usage store for per-job compute tracking
	var usageStore *usage.Store
	var usageTrack *usageTracking
	if nodeDir, err := platform.DefaultNodeDir(""); err != nil {
		fmt.Fprintf(os.Stderr, "   - Warning: Usage tracking disabled (no node dir): %v\n", err)
	} else {
		usageDBPath := filepath.Join(nodeDir, "usage.db")
		store, err := usage.OpenStore(usageDBPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "   - Warning: Usage tracking disabled: %v\n", err)
		} else {
			usageStore = store
			// Close stops the syncer and waits for its final drain before
			// closing the store (citadel-cli#2130).
			usageTrack = newUsageTracking(store)
			defer usageTrack.Close()
			Debug("usage store: %s", usageDBPath)
			// A reservation left held by a previous process is a mesh call that
			// may have been served; the sweep makes it visible once it is old
			// enough that no live process can still own it, and keeps sweeping.
			startHeldMeshChatSweeper(ctx, usageStore, heldMeshChatBound, heldMeshChatSweepInterval)
		}
	}

	// Resolve API key and base URL (used by status server, SSH sync, and terminal)
	apiKey := workAPIKey
	if apiKey == "" {
		apiKey = os.Getenv("CITADEL_API_KEY")
	}

	baseURL := workBaseURL
	if baseURL == "" {
		baseURL = os.Getenv("ACETEAM_URL")
	}
	if baseURL == "" {
		baseURL = os.Getenv("HEARTBEAT_URL") // backward compat
	}
	if baseURL == "" && deviceConfig != nil && deviceConfig.APIBaseURL != "" {
		baseURL = deviceConfig.APIBaseURL
	}
	if baseURL == "" {
		baseURL = "https://aceteam.ai"
	}

	// When --gateway is set, auto-enable the status server on port 8080 so the
	// gateway has a working upstream. This must happen before the status server
	// block below so that the full status server (with token cache, VPN listener,
	// desktop API, etc.) is started correctly.
	if workGateway && workStatusPort == 0 {
		workStatusPort = 8080
	}

	// Full-wipe-guard refusal state for the heartbeat (citadel-cli#742): "is
	// this node's reconcile pass currently being refused?" without shell
	// access to the journal. nodeReconcileHealth.Store is called below at the
	// desired-state pull reconcile loop's construction site (nil until then,
	// and permanently nil when pull reconcile never starts -- kill switch,
	// direct-Redis mode, or an unresolved Headscale node ID), which is why
	// reconcileHealthFrom's caller must nil-check the tracker itself: a nil
	// *reconcile.HealthTracker's State() is itself nil-safe (returns the zero
	// value), so this only needs to short-circuit on a nil Load.
	reconcileHealthFn := func() *status.ReconcileHealth {
		tracker := nodeReconcileHealth.Load()
		if tracker == nil {
			return nil
		}
		return reconcileHealthFrom(tracker.State())
	}

	// Active job-scoped GPU reservations for the heartbeat (citadel-cli#832).
	// reservationHandler is the same handler the startup reconcile above used;
	// ActiveReservations is a pure manifest read, so calling it on every
	// heartbeat tick is cheap. Errors (e.g. workConfigDir=="") degrade to "no
	// reservations" rather than breaking the heartbeat, matching swapStatsFn's
	// nil-on-absence convention.
	reservationsFn := func() []status.GPUReservation {
		list, err := reservationHandler.ActiveReservations()
		if err != nil || len(list) == 0 {
			return nil
		}
		return reservationsFrom(list)
	}

	// GPU arbitration state (gpu blocks, preemption markers) for the
	// heartbeat; a pure manifest read, nil on error or when nothing declares
	// a gpu block. The collector fills live VRAM use per service.
	gpuArbitrationFn := func() []status.GPUServiceState {
		list, err := reservationHandler.GPUArbitrationStates()
		if err != nil {
			return nil
		}
		return list
	}

	cobrowseRecoveryFn := func() bool {
		rn := nodeRunner.Load()
		return rn != nil && rn.CobrowseJobRecoveryAvailable()
	}
	jobTypesFn := func() []string {
		rn := nodeRunner.Load()
		if rn == nil {
			return nil
		}
		return rn.SupportedJobTypes()
	}

	// NVR module per-camera self-heal monitor (citadel-cli#1295). nil when the
	// nvr module is not installed or self-heal is disabled, in which case the
	// provider returns nil and NodeStatus.NVR stays omitted. Constructed once
	// here so the heartbeat collector provider and the OnStatus drivers below
	// share one instance (its backoff state must persist across ticks).
	nvrMonitor := newNVRSelfHealMonitor()
	nvrHealthFn := func() *status.NVRHealth {
		if nvrMonitor == nil {
			return nil
		}
		return nvrHealthFrom(nvrMonitor.Snapshot())
	}
	// Radiology module Orthanc health (citadel-cli#1304). nil without the
	// module; the provider then returns nil and NodeStatus.Radiology stays
	// omitted. The heartbeat reads only the cached snapshot.
	radiologyMonitor := newRadiologyHealthMonitor()
	radiologyHealthFn := func() *status.RadiologyHealth {
		if radiologyMonitor == nil {
			return nil
		}
		return radiologyMonitor.Snapshot()
	}
	// Declared-integration monitor (citadel-cli#1598). Built lazily: with no
	// declaration the provider returns nil and no goroutine starts. The monitor
	// re-derives declarations from the provisioned-service registry and the
	// bridge env on every pass, so a later provision or key rotation is picked up
	// without a worker restart. The gateway registry watcher and the first
	// heartbeat both call ensure() so a bridge provisioned after startup still
	// starts it.
	integrationMonitorState := newWorkIntegrationMonitor(ctx)
	integrationHealthFn := func() []status.IntegrationHealth {
		return integrationMonitorState.health()
	}
	// CI runner role block (citadel-cli#1536). The controller is created
	// later, once the device-authed client and node ID are known, so read it
	// through the package pointer at collection time.
	ciStatusFn := func() *status.CIStatus {
		if c := ciController(); c != nil {
			return ciStatusFrom(c.Snapshot())
		}
		return nil
	}
	// Pairing-display capability probe for the heartbeat (citadel-cli#659
	// P0): can this node render a platform-pushed node:exec pairing code
	// right now? Independent of the pairingdisplay.Manager singleton's
	// pending-code state -- pairingdisplay.DetectSurfaces() always probes
	// fresh (§11) -- so this needs no atomic-pointer indirection the way
	// swapStatsFn/laneActivityFn do.
	pairingDisplayFn := func() *status.PairingDisplayCapability {
		surfaces := pairingdisplay.DetectSurfaces()
		if len(surfaces) == 0 {
			return nil
		}
		return &status.PairingDisplayCapability{Surfaces: surfaces}
	}

	// Cache-index attribution for the heartbeat (citadel #682 P3, design doc
	// §9.2): reads the LIVE store via jobs.CacheIndexStore(), not the
	// on-disk file, so pull/evict/MarkUsed mutations are visible immediately.
	// Safe as a plain closure, not an atomic pointer -- jobs.InitCacheIndexStore
	// runs at the very top of runWork (before this point), well before the
	// status-publisher goroutines below start (the #717 plain-var-vs-atomic
	// lesson: nodeSwapManager/nodeRunner need atomic.Pointer because THEY are
	// populated only after those goroutines are already running; this is not
	// that case). jobs.CacheIndexStore() is nil-safe (returns nil in any
	// process that never initialized it, i.e. every command other than
	// `citadel work`), which is what leaves NodeStatus.Cache omitted there.
	cacheReportFn := func() *status.CacheReport {
		store := jobs.CacheIndexStore()
		if store == nil {
			return nil
		}
		report := cacheReportFrom(store.Snapshot())
		// GC stats (citadel #682 P5, design doc §10.4): additive, read via
		// the atomic pointer above -- nil (jobs.CacheGCEnabled()==false, or
		// not yet constructed) leaves report.Gc omitted, exactly like a
		// pre-P5 node.
		report.Gc = cacheGCReportFrom(cacheGCReconciler.Load().Stats())
		return report
	}

	// Create status collector (used by status server and Redis status publisher)
	var collector *status.Collector
	// Re-detect `meeting` on the heartbeat tick when boot-time detection missed
	// it (module container still inside its start_period). Only for
	// auto-detected capabilities: a manifest-declared set is the operator's word.
	var meetingReconciler *meetingCapReconciler
	if meetingReconcileEligible(role, nodeCaps, workManifest != nil && workManifest.Capabilities != nil) {
		meetingReconciler = newMeetingCapReconciler(capabilities.DetectMeetingCapability, func(ctx context.Context) bool {
			if !subscribeMeetingQueue(ctx) {
				return false
			}
			if collector != nil && statusCaps != nil {
				updated := *statusCaps
				updated.Tags = append(append([]string(nil), statusCaps.Tags...), "meeting")
				collector.SetCapabilities(&updated)
			}
			fmt.Println("   - Meeting capability became available; now advertising the meeting tag")
			return true
		})
	}

	if workStatusPort > 0 {
		collector = status.NewCollector(status.CollectorConfig{
			Role:                  role.Report(),
			EnableMemoryCgroups:   true,
			MemoryCgroupsStateDir: workerMemoryCgroupStateDir(),
			Integrations:          integrationHealthFn,
			ClockState:            clockMonitor,
			NodeName:              nodeName,
			// ConfigDir is normally "" on the heartbeat path (engines are probed,
			// not read from the manifest). Model hotswap (#632) needs it to
			// enumerate installed-but-stopped engines, so pass it only when enabled.
			ConfigDir:           hotswapConfigDir(workConfigDir),
			Services:            nil,
			Capabilities:        statusCaps,
			WorkerLiveness:      workerLivenessFn,
			SwapStats:           swapStatsFn,
			ReconcileHealth:     reconcileHealthFn,
			PinnedServices:      manifestPinnedServices(workManifest),
			ModelHotswap:        status.ModelHotswapEnabled(),
			Reservations:        reservationsFn,
			GPUArbitration:      gpuArbitrationFn,
			LaneActivity:        laneActivityFn,
			HeavyRuns:           heavyRunActivity,
			PairingDisplay:      pairingDisplayFn,
			CacheReport:         cacheReportFn,
			JobTypes:            jobTypesFn,
			CobrowseJobRecovery: cobrowseRecoveryFn,
			BrowserRuntime:      platform.BrowserRuntimeSnapshot,
			AppPods:             appPodListings,
			SandboxedModules:    sandboxedModuleCapability,
			NVRHealth:           nvrHealthFn,
			RadiologyHealth:     radiologyHealthFn,
			CIStatus:            ciStatusFn,
			// The status process may run as a different user than an interactive
			// invoker. Advertise the same machine-level policy the worker enforces.
			PermissionsProvider: loadNodePermissions,
			// The node's default document-parse engine (citadel-cli#2298).
			DocumentParseDefault: nodeDocumentParseDefault,
		})
	}

	// Resolve workspace dir early — needed by both file-operation handlers and
	// the workflow executor, and the workflow executor must be created before the
	// status server starts (its AddRouteRegistrar closure references it).
	wsDir := resolveWorkspaceDir()

	// Workflow executor for WORKFLOW_RUN jobs (#105). Created here so the status
	// server's AddRouteRegistrar closure and the job handler share a single instance.
	wfExec := workflow.NewExecutor(workflow.ExecutorConfig{
		HTTP: workflowHTTPPolicy(network.GetNodeConfigDir()),
		LLM:  workflowLLMPolicy(network.GetNodeConfigDir()),
		Shell: workflow.ShellConfig{
			WorkspaceDir: wsDir,
			// The SAME live shell gate SHELL_COMMAND uses (citadel-cli#1305): a
			// graph with a Shell node needs the `shell` permission + node passcode.
			Gate: jobs.ShellGate{Enabled: nodeShellEnabled, HasPasscode: nodeHasPasscode, VerifyPasscode: nodePasscodeVerifier, State: nodePasscodeState, Throttle: nodePasscodeThrottle},
		},
	})

	// Vendor coding-agent probe service (aceteam #8993 S2): caches which vendor
	// CLIs (claude/codex/gemini/opencode) are installed+authed for the node's
	// OWNING user, served on demand at GET /agent/vendor-agents. Constructed here
	// (the provider closure below needs it), STARTED only when the status server
	// exists (below) so a plain `citadel work` without a pull surface never execs
	// vendor binaries for nothing. Default ON; CITADEL_AGENTS_PROBE=off disables.
	agentsProbeSvc := agentsprobe.NewService(agentsprobe.ServiceConfig{
		Disabled:   agentsProbeDisabled(),
		ProcessUID: os.Getuid(),
		Resolve:    agentsProbeResolver(workManifest),
	})

	// Build the agent introspection & control providers (issue #236). These
	// back the status server's /agent/* endpoints, which the aceteam MCP server
	// wraps as citadel_* tools. They read the shared workerState and act on the
	// live source — never via the Redis job queue, so they work even when job
	// consumption is broken.
	nodeConfigDir := network.GetNodeConfigDir()
	agentProviders := buildAgentProviders(ctx, agentProviderDeps{
		state:                  workerState,
		source:                 source,
		intakeFence:            &agentIntake,
		nodeName:               nodeName,
		headscaleNodeID:        headscaleNodeID,
		role:                   role,
		baseURL:                baseURL,
		deviceConfig:           deviceConfig,
		agentsProbe:            agentsProbeSvc,
		housekeepingJournalDir: housekeepingJournalPath(nodeConfigDir),
		housekeepingPolicyFile: housekeepingPolicyPath(nodeConfigDir),
	})

	// Start status server if enabled
	var controlTLSProvider func() *status.ControlTLSReport
	var statusReadValidator terminal.TokenValidator
	var statusReadOrgID string
	var runningControlPort int
	if workStatusPort > 0 {
		serverCfg := status.ServerConfig{
			Port:        workStatusPort,
			Version:     Version,
			Agent:       agentProviders,
			SelfMeshIPs: selfMeshIPs,
			// Loopback-only peer list carrying this worker's own WireGuard
			// session protocol per peer.
			MeshPeers: workerMeshPeers,
			// The control listener's SSH-key deployment honors the operator's
			// live SSH permission, read strictly per request.
			SSHDeployAllowed: nodeSSHDeployAllowed,
			DesktopAllowed:   nodeDesktopAllowed,
			// Loopback + mesh by default; a LAN bind is an explicit opt-in.
			BindLAN: statusBindLAN(workStatusBindLAN),
			// Read-only /agent/* routes admit only a verified same-owner peer.
			PeerVerifier:     meshPeerVerifier(network.WhoIsPeer),
			ReadPeerVerifier: meshStatusReadVerifier(network.WhoIsPeer, platformAllowedLoginsCached()),
		}

		// Publish the gateway's self-signed leaf cert at GET /gateway-cert.pem so
		// the backend can trust it out-of-band and re-fetch on rotation. The path
		// is the same one the gateway block below serves from; empty when the
		// gateway runs --gateway-no-tls (endpoint then returns 204 = use http).
		if workGateway && !workGatewayNoTLS {
			serverCfg.GatewayCertPath = tlscert.CertPath(workGatewayCertDir)
		}

		// Wire up desktop API auth if org ID is available
		statusOrgID := ""
		if deviceConfig != nil {
			statusOrgID = deviceConfig.OrgID
		}
		if statusOrgID == "" {
			if manifest, _, err := findAndReadManifest(); err == nil {
				statusOrgID = manifest.Node.OrgID
			}
		}
		if statusOrgID != "" && baseURL != "" {
			statusAPIToken := ""
			if deviceConfig != nil {
				statusAPIToken = deviceConfig.DeviceAPIToken
			}
			serverCfg.TokenValidator = terminal.NewCachingTokenValidator(baseURL, statusOrgID, statusAPIToken, 30*time.Second)
			serverCfg.OrgID = statusOrgID
		}

		statusReadValidator, statusReadOrgID = serverCfg.TokenValidator, serverCfg.OrgID

		// Register desktop endpoints when permissions allow and auth is available.
		// The handlers perform per-request readiness checks, so VNC does not need
		// to be running at startup -- a VNC server started later will be picked up
		// automatically without restarting citadel work.
		permsForDesktop := workAppliedPermissions
		if permsForDesktop.Desktop {
			if serverCfg.TokenValidator != nil {
				serverCfg.EnableDesktop = true
				// Per-node passcode gate for the direct-mesh desktop endpoints
				// (aceteam#6524). Loaded fresh per request so a rotated passcode is
				// honored without a worker restart; fails closed when unset.
				serverCfg.PasscodeVerifier = func(pin string) bool {
					return loadNodePermissions().VerifyPasscode(pin)
				}
				Debug("desktop API enabled (per-request VNC readiness checks)")
				// Bundle VNC startup so the shared desktop works with zero
				// manual `citadel vnc enable` (#483). Idempotent, headless-safe,
				// loopback-bound; non-fatal so a missing x11vnc never blocks the worker.
				if verr := platform.EnsureGatewayVNC(platform.DefaultVNCPort); verr != nil {
					fmt.Fprintf(os.Stderr, "   - desktop VNC not auto-started: %v\n", verr)
				}
			} else {
				fmt.Fprintln(os.Stderr, "   - desktop permission granted but API disabled (no org ID for auth)")
			}
		}

		// Gate the MUTATING control endpoints (SSH-key injection) behind a
		// coordinator mTLS client certificate on a dedicated control listener
		// (issue #5028). Enabled only when a fabric CA bundle AND coordinator
		// identities are configured. If construction fails, we log and leave the
		// control listener OFF -- the mutating endpoints then stay refused on the
		// plaintext path (fail closed), never reverting to VPN-origin trust.
		controlPortForVPN := 0
		caBundle := strings.TrimSpace(os.Getenv("CITADEL_FABRIC_CA_BUNDLE"))
		if caBundle == "" {
			// Provision the fabric CA trust root so the mTLS control listener has
			// a trust anchor without manual env config (#5028). Fetched once at
			// startup from the coordinator; a cached bundle is reused on fetch
			// failure so a transient backend blip does not disable SSH-deploy on
			// an already-provisioned node. A CA rotation requires a restart to
			// re-fetch. Fails closed (listener stays off) only on a first-ever
			// cold start with no cache and no reachable backend.
			if bundlePath, berr := status.EnsureFabricCABundle(baseURL, platform.ConfigDir()); berr != nil {
				fmt.Fprintf(os.Stderr, "   - ⚠️ Fabric CA bundle unavailable (%v); mTLS control listener disabled, SSH-key injection refused\n", berr)
			} else {
				caBundle = bundlePath
			}
		}
		if caBundle != "" {
			coordinatorSANs := splitAndTrim(os.Getenv("CITADEL_COORDINATOR_SANS"))
			if len(coordinatorSANs) == 0 {
				// Default to the platform coordinator identity so upgraded nodes
				// allowlist the relay out of the box (#5028). Without at least one
				// SAN the verifier refuses to construct and the listener stays off.
				coordinatorSANs = []string{status.DefaultCoordinatorSAN}
			}
			verifier, verr := status.NewFabricCAVerifier(caBundle, coordinatorSANs)
			if verr != nil {
				fmt.Fprintf(os.Stderr, "   - ⚠️ Coordinator mTLS control listener NOT enabled (%v); SSH-key injection stays refused\n", verr)
			} else {
				var ctrlIPs []net.IP
				if ip4, _ := network.GetGlobalIPv4(); ip4 != "" {
					if ip := net.ParseIP(ip4); ip != nil {
						ctrlIPs = append(ctrlIPs, ip)
					}
				}
				ctrlCert, certErr := tlscert.EnsureCert(tlscert.Config{
					Hostname:    nodeName,
					IPAddresses: ctrlIPs,
					CertDir:     filepath.Join(platform.ConfigDir(), "control-tls"),
				})
				if certErr != nil {
					fmt.Fprintf(os.Stderr, "   - ⚠️ Coordinator mTLS control listener NOT enabled (server cert: %v)\n", certErr)
				} else {
					controlPort := resolveControlPort()
					serverCfg.CAVerifier = verifier
					serverCfg.ControlServerCert = &ctrlCert
					serverCfg.ControlPort = controlPort
					controlPortForVPN = controlPort
					runningControlPort = controlPort
					fmt.Printf("   - Coordinator mTLS control listener enabled on :%d for mutating endpoints\n", controlPort)
				}
			}
		}

		statusServer := status.NewServer(serverCfg, collector)
		controlTLSProvider = statusServer.ControlTLS
		registerCobrowseStageControlRoute(statusServer)

		// Start the vendor-agents probe now that a pull surface exists (aceteam
		// #8993 S2): async startup probe + hourly timer (CITADEL_AGENTS_PROBE_
		// INTERVAL_SECONDS, 0 disables the timer). Never blocks boot; a no-op
		// under the kill switch. The heartbeat never probes — this is the only
		// thing that ever execs a vendor binary.
		agentsProbeSvc.Start(ctx, agentsProbeInterval())

		// Register provisioning API routes. The API lives only on the mTLS
		// control listener behind a coordinator cert (citadel-cli#1318, the
		// #5028 rule); the plaintext listener serves fail-closed stubs.
		if provisionHandler := initProvisionHandler(); provisionHandler != nil {
			registerProvisionControlAPI(statusServer, provisionHandler, nodePermissionsDir)
		}

		// Register workflow API routes (#259). The whole API lives only on the
		// mTLS control listener behind a coordinator cert (citadel-cli#1305, the
		// #5028 rule: mesh origin is not an identity); the plaintext listener
		// serves fail-closed stubs.
		registerControlOnlyAPI(statusServer, workflow.NewServer(wfExec), nil)

		// Register node-local RAG API routes (#589): /rag/index, /rag/query,
		// /rag/status. Served only on the mTLS control listener behind a
		// coordinator cert (citadel-cli#1318) and the operator's live Files
		// permission; the plaintext listener serves fail-closed stubs.
		registerRAGControlAPI(statusServer, rag.NewServer(rag.New(wsDir, "")), nodePermissionsDir)

		// Add VPN listener so the status server is reachable over the tsnet VPN.
		// Bind to the explicit assigned VPN IP (not ":port"); see network.ListenVPN
		// and issue #286.
		if network.IsGlobalConnected() {
			vpnPort := fmt.Sprintf("%d", workStatusPort)
			if vpnLn, vpnIP, err := network.ListenVPN("tcp", vpnPort); err != nil {
				message := statusVPNFailureMessage("Status", serverCfg.BindLAN, err)
				Log("%s", message)
				fmt.Fprintf(os.Stderr, "   - ⚠️ %s\n", message)
			} else {
				statusServer.AddListener(vpnLn)
				Log("status server VPN listener on %s:%s", vpnIP, vpnPort)
				fmt.Printf("   - Status server VPN: http://%s:%d\n", vpnIP, workStatusPort)
			}

			// Also expose the mTLS control listener over the mesh so the
			// coordinator can reach the mutating endpoints via the VPN (#5028).
			if controlPortForVPN > 0 {
				ctrlPort := fmt.Sprintf("%d", controlPortForVPN)
				if ctrlLn, ctrlIP, err := network.ListenVPN("tcp", ctrlPort); err != nil {
					message := statusVPNFailureMessage("Control", serverCfg.BindLAN, err)
					Log("%s", message)
					fmt.Fprintf(os.Stderr, "   - ⚠️ %s\n", message)
				} else {
					statusServer.AddControlListener(ctrlLn)
					Log("control server VPN listener on %s:%s", ctrlIP, ctrlPort)
					fmt.Printf("   - Control server VPN (mTLS): https://%s:%d\n", ctrlIP, controlPortForVPN)
				}
			}
		}

		go func() {
			if serverCfg.TokenValidator != nil {
				if cachingVal, ok := serverCfg.TokenValidator.(*terminal.CachingTokenValidator); ok {
					if err := cachingVal.Start(); err != nil {
						fmt.Fprintf(os.Stderr, "   - ⚠️ Desktop API token cache error: %v\n", err)
					}
				}
				if serverCfg.EnableDesktop {
					fmt.Printf("   - Status server: http://localhost:%d (desktop API enabled)\n", workStatusPort)
				} else {
					fmt.Printf("   - Status server: http://localhost:%d (auth enabled)\n", workStatusPort)
				}
			} else {
				fmt.Printf("   - Status server: http://localhost:%d\n", workStatusPort)
			}
			if err := statusServer.Start(ctx); err != nil && err != context.Canceled {
				fmt.Fprintf(os.Stderr, "   - ⚠️ Status server error: %v\n", err)
			}
		}()
	}

	// Local semantic-search watcher (citadel-cli#617-619, #2446): keeps the
	// node workspace (unless opted out in workspace_index.yaml) and every
	// authorized search root indexed, so a file written there by an upload, a
	// copy or a sync becomes searchable without a manual `citadel rag index`.
	// Independent of the status server; best-effort.
	startSearchWatcher(ctx, wsDir, nodeName)

	// Start SSH key sync if enabled
	if workSSHSync && apiKey != "" {
		syncInterval := time.Duration(workSSHSyncMins) * time.Minute
		sshConfig := nexus.SSHSyncConfig{
			APIToken: apiKey,
			NodeID:   nodeName,
			BaseURL:  baseURL,
		}

		go func() {
			fmt.Printf("   - SSH key sync: enabled (every %dm)\n", workSSHSyncMins)

			// Initial sync
			// Each sync re-reads the operator's SSH permission and is skipped
			// while it is off or the permissions file is unreadable.
			if ran, err := syncAuthorizedKeysIfAllowed(nodePermissionsDir(), sshConfig, nexus.SyncAuthorizedKeys); err != nil {
				fmt.Fprintf(os.Stderr, "   - ⚠️ Initial SSH sync failed: %v\n", err)
			} else if ran {
				fmt.Println("   - ✅ SSH keys synchronized")
			}

			// Periodic sync
			ticker := time.NewTicker(syncInterval)
			defer ticker.Stop()

			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if _, err := syncAuthorizedKeysIfAllowed(nodePermissionsDir(), sshConfig, nexus.SyncAuthorizedKeys); err != nil {
						fmt.Fprintf(os.Stderr, "   - ⚠️ SSH sync failed: %v\n", err)
					}
				}
			}
		}()
	} else if workSSHSync && apiKey == "" {
		fmt.Fprintln(os.Stderr, "   - ⚠️ SSH sync enabled but no API key configured")
	}

	// Construct the status publisher now, but start it only after the runner has
	// every handler registered below. Start publishes immediately, so starting
	// here used to emit a capabilities-less initial heartbeat.
	var startStatusPublisher func()
	// Start status publisher if enabled
	if workRedisStatus {
		// Create collector if not already created
		if collector == nil {
			collector = status.NewCollector(status.CollectorConfig{
				Role:                  role.Report(),
				EnableMemoryCgroups:   true,
				MemoryCgroupsStateDir: workerMemoryCgroupStateDir(),
				Integrations:          integrationHealthFn,
				ClockState:            clockMonitor,
				NodeName:              nodeName,
				ConfigDir:             hotswapConfigDir(workConfigDir),
				Services:              nil,
				Capabilities:          statusCaps,
				WorkerLiveness:        workerLivenessFn,
				SwapStats:             swapStatsFn,
				ReconcileHealth:       reconcileHealthFn,
				PinnedServices:        manifestPinnedServices(workManifest),
				ModelHotswap:          status.ModelHotswapEnabled(),
				Reservations:          reservationsFn,
				GPUArbitration:        gpuArbitrationFn,
				LaneActivity:          laneActivityFn,
				HeavyRuns:             heavyRunActivity,
				PairingDisplay:        pairingDisplayFn,
				CacheReport:           cacheReportFn,
				JobTypes:              jobTypesFn,
				CobrowseJobRecovery:   cobrowseRecoveryFn,
				BrowserRuntime:        platform.BrowserRuntimeSnapshot,
				AppPods:               appPodListings,
				SandboxedModules:      sandboxedModuleCapability,
				NVRHealth:             nvrHealthFn,
				RadiologyHealth:       radiologyHealthFn,
				CIStatus:              ciStatusFn,
				PermissionsProvider:   loadNodePermissions,
				DocumentParseDefault:  nodeDocumentParseDefault,
			})
		}

		// Log VNC status for heartbeat visibility
		heartbeatVNC := platform.GetVNCManager()
		if heartbeatVNC.IsRunning() {
			fmt.Printf("   - VNC detected: port %d (included in heartbeats)\n", heartbeatVNC.Port())
		}

		// Optional, config-gated (default OFF) auto-stop-when-idle reconciler
		// (citadel #416). Built once and registered on whichever publisher runs so
		// it acts on the status the heartbeat already collected (no extra
		// stats/nvidia-smi sweep). nil when the operator has not opted in.
		autoStop := newAutoStopReconciler(workManifest)

		// Optional, config-gated (default OFF) P5 disk-pressure GC reconciler
		// (citadel #682 P5, design doc §10). Built once, like autoStop above,
		// and Stored into the atomic pointer immediately so cacheReportFn's
		// already-defined closure can observe it (including the nil case) as
		// soon as either publisher branch below registers it.
		gcReconciler := newCacheGCReconciler(workManifest)
		cacheGCReconciler.Store(gcReconciler)

		// Fabric Pulse stats collector (citadel-cli#587): GPU + inference-engine
		// internals scraped node-locally on a short interval into a cached block
		// the heartbeat attaches as the optional "stats" field. Runs on its own
		// goroutine; the heartbeat only reads the cache and never blocks on
		// collection. ON by default; CITADEL_HEARTBEAT_STATS=false is the kill
		// switch.
		var pulseStats *pulse.Collector
		if pulse.Disabled() {
			fmt.Printf("   - Heartbeat stats: DISABLED (%s)\n", pulse.EnvVar)
		} else {
			pulseStats = pulse.NewCollector(pulse.CollectorConfig{
				Interval: pulse.ResolveInterval(workHeartbeatStatsInterval),
			})
			go pulseStats.Run(ctx)
			fmt.Printf("   - Heartbeat stats: GPU + inference metrics every %s\n", pulseStats.Interval())
		}

		if useAPIMode && apiSource != nil {
			// API mode: use secure API publisher
			// Get org ID from device config (saved during init)
			orgID := ""
			if deviceConfig != nil {
				orgID = deviceConfig.OrgID
			}
			// Fallback to manifest if not in device config
			if orgID == "" {
				if manifest, _, err := findAndReadManifest(); err == nil {
					orgID = manifest.Node.OrgID
				}
			}

			if orgID == "" {
				fmt.Fprintln(os.Stderr, "   - ⚠️ API status publisher requires org-id (run 'citadel init' first)")
			} else {
				// Shared bridge-endpoints provider (citadel#624 Phase A): the SAME
				// instance is wired into BOTH node-state reporters below so they
				// report byte-identical bridge facts rather than two
				// independently-computed snapshots that could disagree (the
				// "two-reporter flap" the citadel#624 design review called out as
				// must-resolve).
				bridgeEndpoints := newWhatsAppBridgeModuleProvider()

				// Periodically report ActualState (installed modules + health)
				// to the control plane (#353, report-only v1). Headless `citadel
				// work` is the production node entrypoint, so it must report too
				// — not just the TUI. Same device-authed client and opt-out gate
				// as activity telemetry; node_id is the canonical Headscale ID. The
				// bridge row is exempt from that opt-out gate — see
				// nodestate.Emitter.reportOnce's doc comment.
				if emitter := nodestate.New(nodestate.Config{
					Poster:          apiSource.Client(),
					Inspector:       newCIAwareInspector(nodestate.DockerInspector()),
					BridgeEndpoints: bridgeEndpoints,
					ConfigDir:       platform.ConfigDir(),
					NodeID:          headscaleNodeID,
					Version:         Version,
				}); emitter != nil {
					go emitter.Run(ctx)
					fmt.Printf("   - Node-state reporting: every %s\n", nodestate.DefaultInterval)
				}

				// Desired-state PULL reconcile loop (aceteam#4273), ON by default.
				// The node periodically pulls its control-plane-assigned DesiredState
				// (protobuf) and converges via the SAME reconcile engine + live
				// ModuleOps adapter MODULE_SET uses. Wired in the worker path ONLY
				// (never the control center) so a node runs exactly one converge loop.
				// Disable fleet-wide with the CITADEL_RECONCILE_PULL kill switch.
				//
				// The loop is keyed by the Headscale numeric node ID, NOT the hostname
				// (aceteam#535). The desired-state serve endpoint matches rows by a raw
				// `.eq("node_id", <path param>)` against `fabric_node_status.node_id`,
				// which the backend upserts as the Headscale numeric ID (see
				// python-backend/worker/node_status/worker.py). Fetching by hostname
				// never matches any desired row, so the loop is non-functional. The
				// report path is symmetric: the node-state worker re-resolves the
				// reported id via `get_node_info`, which accepts the numeric ID, so
				// reporting the numeric ID keys `node_module_state` correctly too.
				// CI runner role controller (citadel-cli#1536). Wired here, beside
				// the converge loop, because it needs the same device-authed client
				// and Headscale node ID (the broker keys by node). On a node without
				// the ci-runner module it reads the lockfile once per pass and
				// reports nothing.
				startCIRunnerController(ctx, apiSource.Client(), headscaleNodeID, func(format string, args ...any) {
					fmt.Printf("   - "+format+"\n", args...)
				})

				if loop := newReconcileLoop(apiSource.Client(), headscaleNodeID, bridgeEndpoints); loop != nil {
					nodeReconcileLoop.Store(loop)
					// Publish the loop's HealthTracker for the heartbeat
					// (citadel-cli#742) BEFORE Run starts, so the very first pass's
					// outcome is already visible to reconcileHealthFn.
					nodeReconcileHealth.Store(loop.Health())
					go func() {
						runErr := loop.Run(ctx, func(_ reconcile.Plan, _ reconcile.ApplyResult, passErr error) {
							// A full-wipe-guard refusal is already logged, loudly and
							// then on a decaying cadence, by the Health tracker's own
							// logf (see newReconcileLoop) -- printing it again here on
							// every single pass would reproduce the exact noise
							// citadel-cli#742 exists to fix (4574 identical WARNs over
							// 5 days on a dev node). Any OTHER pass-level error (fetch
							// failure, list failure, ...) still prints every time, same
							// as before.
							if passErr != nil && !errors.Is(passErr, reconcile.ErrFullWipeRefused) {
								fmt.Fprintf(os.Stderr, "   - ⚠️ reconcile pass error: %v\n", passErr)
							}
						})
						if runErr != nil && runErr != context.Canceled {
							fmt.Fprintf(os.Stderr, "   - ⚠️ reconcile loop error: %v\n", runErr)
						}
					}()
					fmt.Printf("   - Desired-state pull: ENABLED (reconcile every %s)\n", reconcile.DefaultInterval)
				} else if !reconcile.PullDisabled() && headscaleNodeID == "" {
					// Pull is on (not killed) but the Headscale ID never resolved: skip
					// rather than fetch/report under the wrong key. Log why — a silent
					// skip here is exactly the non-functional-loop failure aceteam#535
					// describes.
					fmt.Fprintln(os.Stderr, "   - ⚠️ Desired-state pull enabled but Headscale node ID is unresolved; skipping (fetching by the wrong key would never match desired rows)")
				}

				apiPublisher, err := heartbeat.NewAPIPublisher(heartbeat.APIPublisherConfig{
					Client:          apiSource.Client(),
					NodeID:          nodeName,
					HeadscaleNodeID: headscaleNodeID,
					StableNodeID:    resolveStableNodeID(),
					Machine:         startupMachineReport(),
					OrgID:           orgID,
					AgentVersion:    Version,
					DebugFunc:       Debug,
					MarkerDir:       network.GetNodeConfigDir(),
				}, collector)
				if err != nil {
					fmt.Fprintf(os.Stderr, "   - ⚠️ Failed to create API publisher: %v\n", err)
				} else {
					// Include current permissions in heartbeat
					apiPublisher.SetPermissionsProvider(func() *heartbeat.PermissionState {
						return currentPermissionsForHeartbeat(workAppliedPermissions)
					})
					if autoStop != nil {
						apiPublisher.SetOnStatus(func(s *status.NodeStatus) { autoStop.Reconcile(s) })
					}
					// Cache index resident-implies-used reconciler (citadel #682
					// P2a). Unconditional (no opt-in flag, unlike autoStop) --
					// see cacheIndexMarkUsedReconciler's doc comment.
					apiPublisher.SetOnStatus(cacheIndexMarkUsedReconciler)
					// P5 disk-pressure GC reconciler (citadel #682 P5, design doc
					// §10) -- config-gated like autoStop above; nil when
					// jobs.CacheGCEnabled() is false.
					if gcReconciler != nil {
						apiPublisher.SetOnStatus(func(s *status.NodeStatus) { gcReconciler.Reconcile(s) })
					}
					if inferenceQueueReconciler != nil {
						inferenceQueueReconciler.Log = Log
						// Ignore the passed-in NodeStatus and re-check serving via
						// nodeIsServingModels (DiscoverLocalEngines) rather than reading
						// NodeStatus.Services: that snapshot still lists a
						// non-answering engine (Health="starting", just not
						// "healthy"), which is exactly the false-positive #649 fixed
						// for the startup check this reconciler mirrors. Reusing the
						// canonical check here keeps the two paths agreeing.
						//
						// Dispatched via `go` deliberately: nodeIsServingModels's 5s
						// context deadline does NOT bound the underlying `docker ps`
						// (listRunningContainerNames uses exec.Command, not
						// CommandContext), so a wedged container runtime can block this
						// call indefinitely. Running it inline in the OnStatus fan-out
						// would stall every subsequent heartbeat publish -- exactly the
						// liveness regression #548's watchdog work exists to prevent.
						// This means a wedged runtime leaves that probe blocked
						// indefinitely -- but the reconciler self-limits to ONE
						// in-flight probe (an internal `probing` guard under its
						// mutex), so a wedge costs exactly one permanently-blocked
						// goroutine, not one per heartbeat tick forever. See
						// TestInferenceQueueReconciler_ConcurrentReconcile.
						apiPublisher.SetOnStatus(func(_ *status.NodeStatus) { go inferenceQueueReconciler.Reconcile(ctx) })
					}
					if meetingReconciler != nil {
						apiPublisher.SetOnStatus(func(_ *status.NodeStatus) { go meetingReconciler.Reconcile(ctx) })
					}
					if nvrMonitor != nil {
						// NVR per-camera self-heal (citadel-cli#1295). Dispatched
						// via `go` because a stall recovery shells out to
						// `docker restart`, which blocks ~30s -- running it inline
						// in the OnStatus fan-out would stall every heartbeat
						// publish. The monitor self-limits to one in-flight
						// Reconcile (an internal guard), so a wedged runtime costs
						// at most one blocked goroutine, not one per tick.
						apiPublisher.SetOnStatus(func(_ *status.NodeStatus) { go nvrMonitor.Reconcile(ctx) })
					}
					if radiologyMonitor != nil {
						// Orthanc health probe (citadel-cli#1304), off the publish
						// path; the monitor keeps one probe in flight.
						apiPublisher.SetOnStatus(func(_ *status.NodeStatus) { go radiologyMonitor.Reconcile(ctx) })
					}
					if pulseStats != nil {
						apiPublisher.SetStatsProvider(pulseStats.Latest)
					}
					apiPublisher.SetAutoUpdateProvider(autoUpdateReportFn)
					apiPublisher.SetControlTLSProvider(controlTLSProvider)
					apiPublisher.SetDeclaredSessionsProvider(declaredSessionsFn)
					startStatusPublisher = func() {
						go func() {
							fmt.Printf("   - API status: %s (every 30s)\n", apiPublisher.PubSubChannel())
							if err := apiPublisher.Start(ctx); err != nil && err != context.Canceled {
								fmt.Fprintf(os.Stderr, "   - ⚠️ API status publisher error: %v\n", err)
							}
						}()
					}
				}
			}
		} else if workRedisURL != "" {
			// Legacy mode: direct Redis publisher
			// Get device code from flag or environment
			deviceCode := workDeviceCode
			if deviceCode == "" {
				deviceCode = os.Getenv("CITADEL_DEVICE_CODE")
			}

			redisPublisher, err := heartbeat.NewRedisPublisher(heartbeat.RedisPublisherConfig{
				RedisURL:        workRedisURL,
				RedisPassword:   workRedisPass,
				NodeID:          nodeName,
				HeadscaleNodeID: headscaleNodeID,
				StableNodeID:    resolveStableNodeID(),
				Machine:         startupMachineReport(),
				DeviceCode:      deviceCode,
				AgentVersion:    Version,
				ChannelOverride: workStatusChannel,
				DebugFunc:       Debug,
				MarkerDir:       network.GetNodeConfigDir(),
			}, collector)
			if err != nil {
				fmt.Fprintf(os.Stderr, "   - ⚠️ Failed to create Redis publisher: %v\n", err)
			} else {
				// Include current permissions in heartbeat
				redisPublisher.SetPermissionsProvider(func() *heartbeat.PermissionState {
					return currentPermissionsForHeartbeat(workAppliedPermissions)
				})
				if autoStop != nil {
					redisPublisher.SetOnStatus(func(s *status.NodeStatus) { autoStop.Reconcile(s) })
				}
				// Cache index resident-implies-used reconciler (citadel #682
				// P2a). Unconditional (no opt-in flag, unlike autoStop) -- see
				// cacheIndexMarkUsedReconciler's doc comment.
				redisPublisher.SetOnStatus(cacheIndexMarkUsedReconciler)
				// P5 disk-pressure GC reconciler (citadel #682 P5, design doc
				// §10) -- config-gated like autoStop above; nil when
				// jobs.CacheGCEnabled() is false.
				if gcReconciler != nil {
					redisPublisher.SetOnStatus(func(s *status.NodeStatus) { gcReconciler.Reconcile(s) })
				}
				if meetingReconciler != nil {
					redisPublisher.SetOnStatus(func(_ *status.NodeStatus) { go meetingReconciler.Reconcile(ctx) })
				}
				if nvrMonitor != nil {
					// NVR per-camera self-heal (citadel-cli#1295). Dispatched via
					// `go` (a stall recovery shells `docker restart`, ~30s) with
					// the monitor's own one-in-flight guard -- same reasoning as
					// the API-mode registration above.
					redisPublisher.SetOnStatus(func(_ *status.NodeStatus) { go nvrMonitor.Reconcile(ctx) })
				}
				if radiologyMonitor != nil {
					// Orthanc health probe (citadel-cli#1304); same reasoning as
					// the API-mode registration above.
					redisPublisher.SetOnStatus(func(_ *status.NodeStatus) { go radiologyMonitor.Reconcile(ctx) })
				}
				if pulseStats != nil {
					redisPublisher.SetStatsProvider(pulseStats.Latest)
				}
				redisPublisher.SetAutoUpdateProvider(autoUpdateReportFn)
				redisPublisher.SetDeclaredSessionsProvider(declaredSessionsFn)
				startStatusPublisher = func() {
					go func() {
						fmt.Printf("   - Redis status: %s (every 30s)\n", redisPublisher.PubSubChannel())
						if deviceCode != "" {
							fmt.Printf("   - Device code: %s (for config lookup)\n", deviceCode[:8]+"...")
						}
						if err := redisPublisher.Start(ctx); err != nil && err != context.Canceled {
							fmt.Fprintf(os.Stderr, "   - ⚠️ Redis status publisher error: %v\n", err)
						}
					}()
				}
			}

			// Start config queue consumer for device configuration jobs
			configConsumer, err := heartbeat.NewConfigConsumer(heartbeat.ConfigConsumerConfig{
				RedisURL:       workRedisURL,
				RedisPassword:  workRedisPass,
				PermissionsDir: nodePermissionsDir(),
				WorkspaceDir:   wsDir,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "   - ⚠️ Failed to create config consumer: %v\n", err)
			} else {
				go func() {
					fmt.Printf("   - Config queue: %s (listening for device config)\n", configConsumer.QueueName())
					if err := configConsumer.Start(ctx); err != nil && err != context.Canceled {
						fmt.Fprintf(os.Stderr, "   - ⚠️ Config consumer error: %v\n", err)
					}
				}()
			}

			// Start config Pub/Sub subscriber for real-time config updates
			configSubscriber, err := heartbeat.NewConfigSubscriber(heartbeat.ConfigSubscriberConfig{
				RedisURL:       workRedisURL,
				RedisPassword:  workRedisPass,
				NodeID:         nodeName,
				PermissionsDir: nodePermissionsDir(),
				WorkspaceDir:   wsDir,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "   - ⚠️ Failed to create config subscriber: %v\n", err)
			} else {
				go func() {
					defer configSubscriber.Close() // Ensure Redis connection is cleaned up
					fmt.Printf("   - Config subscriber: %s (real-time config updates)\n", configSubscriber.Channel())
					if err := configSubscriber.Start(ctx); err != nil && err != context.Canceled {
						fmt.Fprintf(os.Stderr, "   - ⚠️ Config subscriber error: %v\n", err)
					}
				}()
			}
		}
	}

	// Start terminal server if enabled
	// Console permission gate (aceteam#6524): the terminal server's own VPN
	// listener is directly dialable by any mesh peer, so starting it must be
	// gated on the operator opting the `console` permission in — not just the
	// --terminal flag. A fresh node has `console` default-DENY, so it does NOT
	// stand up a terminal listener on the org mesh. When enabled, the passcode
	// verifier below additionally gates every connection.
	terminalPerms := workAppliedPermissions
	if workTerminal && !terminalPerms.Console {
		fmt.Fprintln(os.Stderr, "   - Terminal (console) disabled: enable the 'console' permission + set a node passcode to allow remote terminal access")
		workTerminal = false
	}
	if workTerminal {
		// Check platform support
		if runtime.GOOS == "windows" {
			fmt.Fprintln(os.Stderr, "   - ⚠️ Terminal server is not supported on Windows")
		} else {
			// Get org ID from device config (saved during init), fall back to manifest
			orgID := ""
			if deviceConfig != nil {
				orgID = deviceConfig.OrgID
			}
			if orgID == "" && workManifest != nil {
				orgID = workManifest.Node.OrgID
			}
			if orgID == "" {
				if manifest, _, err := findAndReadManifest(); err == nil {
					orgID = manifest.Node.OrgID
				}
			}

			if orgID == "" {
				fmt.Fprintln(os.Stderr, "   - ⚠️ Terminal server requires org-id (run 'citadel init' first)")
			} else {
				termConfig := terminal.DefaultConfig()
				termConfig.OrgID = orgID
				termConfig.AuthServiceURL = baseURL
				termConfig.Version = Version
				termConfig.PermissionSource = loadNodePermissionsStrict

				// Per-node passcode gate (aceteam#6524). Loaded fresh via the
				// closure on each connection so a passcode rotated at runtime (via
				// APPLY_DEVICE_CONFIG or the Control Center) is honored without a
				// worker restart. Fails closed when no passcode is set.
				termConfig.PasscodeVerifier = func(pin string) bool {
					return loadNodePermissions().VerifyPasscode(pin)
				}
				// Lets the reject response distinguish passcode_not_set from
				// passcode_invalid (citadel#753); see terminal.Config.PasscodeHasPasscode.
				termConfig.PasscodeHasPasscode = func() bool {
					return loadNodePermissions().HasPasscode()
				}

				// Best-effort: provision a Citadel-managed tmux binary so persistent
				// terminal sessions "just work" on nodes without a system tmux. This
				// is non-fatal — if it fails or the platform is gated, the terminal
				// server falls back to a bare (non-persistent) shell. Skip when tmux
				// is already resolvable or when explicitly disabled.
				ensureManagedTmux()
				if workTerminalHost != "" {
					termConfig.Host = workTerminalHost
				}
				if workTerminalPort > 0 {
					termConfig.Port = workTerminalPort
				}
				if workTerminalDebug {
					termConfig.Debug = true
				}

				// Use CachingTokenValidator for production
				termAPIToken := ""
				if deviceConfig != nil {
					termAPIToken = deviceConfig.DeviceAPIToken
				}
				cachingAuth := terminal.NewCachingTokenValidator(
					baseURL,
					orgID,
					termAPIToken,
					termConfig.TokenRefreshInterval,
					workerState.ObservePlatform,
				)
				platformRedials = append(platformRedials, cachingAuth.RedialPlatformConnections)

				termServer := terminal.NewServer(termConfig, cachingAuth)

				// Trust verified mesh peers on the VPN listener so `citadel connect
				// <name>` works with no platform-minted token (citadel #585). This is
				// additive: the token path is preserved and takes precedence, and the
				// localhost/LAN bind still requires a token. See terminal.resolveAuth.
				termServer.SetMeshResolver(meshIdentityResolver{})

				// Add VPN listener so the terminal server is reachable over the tsnet VPN.
				// Bind to the explicit assigned VPN IP (not ":port") so inbound
				// connections from the platform relay (which dials ws://<vpn_ip>:7860)
				// are matched by tsnet. See network.ListenVPN and issue #286.
				if network.IsGlobalConnected() {
					vpnPort := fmt.Sprintf("%d", termConfig.Port)
					if vpnLn, vpnIP, err := network.ListenVPN("tcp", vpnPort); err != nil {
						// Loud (not Debug): if the terminal server cannot bind to the
						// VPN IP it is unreachable for the mobile/relay terminal even
						// though localhost works, which is hard to diagnose otherwise.
						Log("terminal server VPN listener failed (LAN-only): %v", err)
						fmt.Fprintf(os.Stderr, "   - ⚠️ Terminal server VPN listener failed (LAN-only): %v\n", err)
					} else {
						termServer.AddListener(vpnLn)
						Log("terminal server VPN listener on %s:%s", vpnIP, vpnPort)
						fmt.Printf("   - Terminal server VPN: ws://%s:%d/terminal\n", vpnIP, termConfig.Port)
					}
				}

				go func() {
					// Start the token cache
					if err := cachingAuth.Start(); err != nil {
						fmt.Fprintf(os.Stderr, "   - ⚠️ Token cache error: %v\n", err)
					}

					fmt.Printf("   - Terminal server: ws://%s:%d/terminal\n", termConfig.Host, termConfig.Port)
					if err := termServer.Start(); err != nil {
						fmt.Fprintf(os.Stderr, "   - ⚠️ Terminal server error: %v\n", err)
					}
				}()
			}
		}
	}

	// Start the interactive browser-session stream server (citadel-cli#794) so a
	// viewer can screencast + drive a running co-browse session (#793) over the
	// mesh. Best-effort and unconditional: never fails the worker.
	startCobrowseStreamServer()

	// Start the on-node SOCKS5 egress relay (citadel #787), when enabled. See
	// resolveEgressRelay for the enable precedence; no-op (logged) when off or
	// not connected to the AceTeam Network. Never fails the worker.
	startEgressRelay(ctx)

	// Supervise the stream host (citadel-cli#1353) while the Streams
	// permission is on and a definition is in the local store. Never fails
	// the worker; stops the host within one check when Streams turns off.
	startStreamSupervisor(ctx)

	// Dispatched work signs its receipts with the SAME machine-convergent node
	// identity the AEP chat receipt + CSR path use (aceteam#10876 C7 / #1287).
	// Constructed ONCE here, above the gateway block, so the serving-side borrow
	// receipts (citadel-cli#1289, wired into gw.SetBorrowServer below), the
	// HANDLER-signed path (FILE_INDEX, embedding), and the RUNNER-signed path
	// (LLM_INFERENCE) all share one signer. NodeID prefers the fabric node id
	// (#8139), else the signer's fingerprint. Injected (never resolved inside
	// internal/worker or internal/gateway) so a test never signs with this box's
	// real node identity.
	workReceiptSigner := nodeidentity.Convergent(network.GetNodeConfigDir())
	workReceiptNodeID := servingReceiptNodeID(nodeName)

	// Start in-process HTTPS gateway if enabled
	if workGateway {
		// Validate that gateway port does not collide with upstream ports
		upstreamPorts := map[int]string{
			workStatusPort:       "status-port",
			workTerminalPort:     "terminal-port",
			workGatewayVNC:       "gateway-vnc-port",
			workGatewayEmbedding: "gateway-embedding-port",
		}
		if name, collision := upstreamPorts[workGatewayPort]; collision {
			fmt.Fprintf(os.Stderr, "Error: gateway port %d collides with --%s; choose a different --gateway-port\n", workGatewayPort, name)
			os.Exit(1)
		}

		// Fetch VPN IPs for TLS certificate SANs
		var vpnIPs []net.IP
		if network.IsGlobalConnected() {
			if netStatus, err := network.GetGlobalStatus(ctx); err == nil && netStatus.Connected {
				if netStatus.IPv4 != "" {
					if ip := net.ParseIP(netStatus.IPv4); ip != nil {
						vpnIPs = append(vpnIPs, ip)
					}
				}
				if netStatus.IPv6 != "" {
					if ip := net.ParseIP(netStatus.IPv6); ip != nil {
						vpnIPs = append(vpnIPs, ip)
					}
				}
			}
		}

		// Set up TLS (unless --gateway-no-tls)
		var gwTLSConfig *tls.Config
		if !workGatewayNoTLS {
			cert, err := tlscert.EnsureCert(tlscert.Config{
				Hostname:    nodeName,
				IPAddresses: vpnIPs,
				CertDir:     workGatewayCertDir,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: TLS certificate error: %v\n", err)
				os.Exit(1)
			}
			gwTLSConfig = &tls.Config{
				Certificates: []tls.Certificate{cert},
				MinVersion:   tls.VersionTLS12,
				NextProtos:   []string{"http/1.1"},
			}
			fmt.Printf("   - Gateway TLS: self-signed (cert: %s)\n", tlscert.CertPath(workGatewayCertDir))
		}

		// Build upstream addresses
		statusAddr := fmt.Sprintf("127.0.0.1:%d", workStatusPort)
		termAddr := fmt.Sprintf("127.0.0.1:%d", workTerminalPort)
		vncAddr := fmt.Sprintf("127.0.0.1:%d", workGatewayVNC)
		embeddingAddr := fmt.Sprintf("127.0.0.1:%d", workGatewayEmbedding)

		// Start the in-process websockify bridge when desktop permissions allow.
		// The gateway proxies "/vnc/..." to vncAddr (workGatewayVNC, e.g. 6080)
		// as a raw byte pump, but x11vnc only speaks raw RFB over TCP on 5900.
		// This bridge terminates the browser's WebSocket and forwards RFB bytes
		// to the TCP VNC port, which is the role classic websockify plays.
		//
		// The bridge is started unconditionally when desktop is permitted.
		// Per-connection VNC dial uses retry with backoff, so a VNC server
		// started after "citadel work" is picked up automatically.
		gatewayPerms := workAppliedPermissions
		if gatewayPerms.Desktop {
			gatewayVNC := platform.GetVNCManager()
			vncPort := gatewayVNC.Port()
			if vncPort == 0 {
				vncPort = platform.DefaultVNCPort
			}
			bridge := websockify.NewBridge(websockify.Config{
				ListenPort: workGatewayVNC,
				VNCAddress: fmt.Sprintf("127.0.0.1:%d", vncPort),
				Logger:     Debug,
			})
			fmt.Printf("   - VNC bridge: ws://127.0.0.1:%d -> 127.0.0.1:%d (websockify, lazy connect)\n", workGatewayVNC, vncPort)
			go func() {
				if err := bridge.Start(ctx); err != nil && err != context.Canceled {
					fmt.Fprintf(os.Stderr, "   - Warning: VNC bridge error: %v\n", err)
				}
			}()
		}

		// Create gateway server
		gw := gateway.NewServer(gateway.Config{
			Port:          workGatewayPort,
			ListenAddress: fmt.Sprintf("%s:%d", workGatewayBind, workGatewayPort),
			TLSConfig:     gwTLSConfig,
			NodeName:      nodeName,
		})

		// Load and apply permissions
		perms := workAppliedPermissions
		gw.SetPermissions(perms)
		gw.SetPermissionSource(loadNodePermissionsStrict)

		// Model swapper (citadel-cli#686, construction-order fix): wired here, at
		// gateway-construction time, NOT after buildNodeJobHandlers further down —
		// that ordering (chat router wired and gw.Start already running before the
		// swap manager even exists) was the bug. newSwapManagerAdapter wraps the
		// nodeSwapManager atomic.Pointer declared above (populated later by
		// buildNodeJobHandlers), so this reference resolves to the real manager
		// once that Store happens, without moving buildNodeJobHandlers earlier or
		// adding a second atomic pointer. See cmd/gateway_swap.go and
		// internal/gateway/chat_route.go's SetModelSwapper doc comment for what
		// this does (make the swapper reachable) and does not yet do (call it from
		// the chat route — deferred to #686's larger scope).
		gw.SetModelSwapper(newSwapManagerAdapter(&nodeSwapManager))

		// Service ingress / exposure (issue #598): wire the identity resolver
		// (private/org visibility) and the per-node link-token signing key so an
		// exposed service under /expose/<name>/ can be gated by mesh identity or a
		// signed link token. Harmless when nothing is exposed.
		gw.SetMeshResolver(gatewayMeshResolver{})
		// /v1/* callers: same-host (loopback) or a verified same-owner mesh peer;
		// the operator's platform-infra allowlist (platform-exposure.json) adds
		// named platform logins. See internal/gateway/v1_auth.go.
		gw.SetV1AllowedLogins(platformAllowedLoginsCached())
		// Calls served to a verified mesh peer are metered through the usage
		// outbox; with no usage store they are refused, never served unseen.
		gw.SetMeshChatMeter(newUsageMeshChatMeter(usageStore, nodeName))
		gw.SetStatusReadTokenValidator(statusReadValidator, statusReadOrgID)
		warnGatewayLANBind("--gateway-bind", workGatewayBind)
		if key, err := config.LoadOrCreateExposeSigningKey(platform.ConfigDir()); err != nil {
			Log("warning: gateway link-token signing disabled: %v", err)
		} else {
			gw.SetExposeSigningKey(key)
		}
		// Re-wire exposures persisted by a previous run BEFORE the gateway serves,
		// so there is no window in which a valid exposure 404s (#647).
		restoreExposures(gw)

		// Register upstreams (same routes as cmd/serve.go)
		gw.AddUpstream("/health", &gateway.Upstream{Address: statusAddr})
		gw.AddUpstream("/status", &gateway.Upstream{Address: statusAddr})
		gw.AddUpstream("/worker", &gateway.Upstream{Address: statusAddr})
		gw.AddUpstream("/ping", &gateway.Upstream{Address: statusAddr})
		gw.AddUpstream("/services", &gateway.Upstream{Address: statusAddr})
		gw.AddUpstream("/api/screenshot", &gateway.Upstream{Address: statusAddr})
		gw.AddUpstream("/api/actions", &gateway.Upstream{Address: statusAddr})
		gw.AddUpstream("/ssh/authorized-keys", &gateway.Upstream{Address: statusAddr})
		gw.AddUpstream("/provision", &gateway.Upstream{Address: statusAddr})
		gw.AddUpstream("/workflow", &gateway.Upstream{Address: statusAddr})

		// Embedding upstream (issue #351): route the already-metered
		// /v1/embeddings path to the local TEI service (default 127.0.0.1:8102).
		gw.AddUpstream("/v1/embeddings", &gateway.Upstream{Address: embeddingAddr, RewriteHost: true})

		// Chat routing (issue #581): expose /v1/chat/completions (+ /v1/completions
		// and /v1/models) with model->engine resolution so mesh-direct chat to this
		// node reaches whichever local engine serves the requested model.
		gw.SetChatRouter(newLocalChatLister())
		// Installed-but-stopped fallback (citadel-cli#686): on a running-engine
		// miss, resolveWithFallback also checks whether an installed-but-stopped
		// engine would serve the model and, if so, swaps it in via the
		// gw.SetModelSwapper wired above before routing -- closing the "one node
		// answers the same question two ways" gap between this HTTP path and the
		// worker job path's hotswap. hotswapConfigDir(workConfigDir) applies the
		// SAME enable/configDir gate the heartbeat's installed-engine advertising
		// already uses, so this fallback is live exactly when the heartbeat would
		// already be advertising the same candidates as swap-in-able.
		gw.SetInstalledModelLister(newInstalledModelLister(hotswapConfigDir(workConfigDir)))
		// Node-routed request recorder (citadel #691): gives ollama/bonsai/
		// llamacpp/unlimited-ocr -- which expose no scrapeable request metric --
		// a real last_request_at in the heartbeat instead of "never". Read back
		// by status.Collector.nodeRoutedIdle via the shared process-wide log.
		gw.SetRequestRecorder(status.RecordEngineRequest)

		// Authenticated read-only model-cache serving (citadel-cli#1013): let an
		// authorized same-owner mesh peer inspect and retrieve ALREADY-cached
		// artifacts from this node's durable cache index (no fresh upstream
		// download). Reuses this same gateway's mesh resolver + permissions (wired
		// above) as the gate; the provider reads the process-wide cache index store
		// (jobs.InitCacheIndexStore, called at startup) per request. A nil store
		// (index disabled) makes the routes 404 after the gate, never crash.
		gw.SetCacheServer(func() (*cacheindex.Index, string) {
			store := jobs.CacheIndexStore()
			if store == nil {
				return nil, ""
			}
			return store.Snapshot(), cacheindex.DefaultCacheRoot()
		})

		// Peer-service borrowing, serving side (citadel-cli#1289). Opt-in through
		// borrow-serve.yaml (the deprecated CITADEL_BORROW_SERVE env var is honoured
		// for one release when the file does not set it; default OFF): when enabled,
		// a same-owner mesh peer (or the platform infra identity) can borrow a loopback service
		// (embedding -> TEI, transcription -> whisper) over this same gateway, with
		// a signed serving work receipt + work record. Reuses the mesh resolver +
		// the machine-convergent signer wired above; the platform allowlist is the
		// SAME platform-exposure.json the gateway's platform exposures already
		// honor. A nil usage store leaves serving signing intact (still fails closed
		// when unsigned) but writes no local ledger row. When off, SetBorrowServer
		// is not called, so the /borrow/ routes are never registered.
		// Batch-class peer compute calls (aceteam#16045 S5) yield to the node's own
		// dispatched work as well as to interactive gateway calls: while any worker
		// job is in flight, a batch call is shed with 429 and the caller backs off.
		gw.SetBatchBusyProbe(func() bool { return workerState.Snapshot().InFlight > 0 })

		borrowOn, borrowSource := borrowServeEnabled(network.GetNodeConfigDir())
		switch borrowSource {
		case config.BorrowServeSourceEnv:
			fmt.Printf("   - Peer-service borrowing: %s is deprecated; set enabled in %s instead (the file wins when set)\n", config.BorrowServeEnvVar, config.BorrowServeFile)
		case config.BorrowServeSourceInvalid:
			fmt.Printf("   - Peer-service borrowing: %s is unreadable or malformed; serving stays OFF\n", config.BorrowServeFile)
		}
		if borrowOn {
			var borrowInsertUsage func(usage.UsageRecord) error
			if usageStore != nil {
				borrowInsertUsage = func(r usage.UsageRecord) error { return usageStore.Insert(r) }
			}
			gw.SetBorrowServer(buildBorrowServeConfig(borrowServerDeps{
				Signer:        workReceiptSigner,
				NodeID:        workReceiptNodeID,
				NodeName:      nodeName,
				InsertUsage:   borrowInsertUsage,
				AllowedLogins: platformAllowedLogins,
			}))
			fmt.Println("   - Peer-service borrowing: serving ENABLED (same-owner/platform-infra, signed receipts)")
		}

		gw.AddUpstream("/vnc", &gateway.Upstream{
			Address:     vncAddr,
			StripPrefix: true,
			WebSocket:   true,
		})

		gw.AddUpstream("/terminal", &gateway.Upstream{
			Address:     termAddr,
			StripPrefix: false,
			WebSocket:   true,
		})

		// H.264 desktop stream through the gateway (citadel-cli#501): loopback
		// server, no raw mesh listener, same desktop gate as /vnc.
		if gatewayPerms.Desktop {
			if err := startGatewayH264(ctx, gw, deskstream.DefaultPort); err != nil {
				fmt.Printf("   - H.264 stream unavailable (VNC only): %v\n", err)
			} else {
				fmt.Printf("   - H.264 stream: gateway %s -> 127.0.0.1:%d (loopback only)\n", deskstream.StreamPath, deskstream.DefaultPort)
			}
		}

		// Expose provisioned MODULES on the mesh through the gateway
		// (aceteam-ai/citadel-cli#447), driven entirely by the provisioned-service
		// registry -- no per-module code here. Each module binds an auto-selected
		// free host port that nothing on the tsnet stack listens on, so it is
		// reached only via a /modules/<prefix> gateway route (StripPrefix so its own
		// paths map through). Wire the registry so module routes are gated by the
		// capability each module DECLARED, register every recorded module up front
		// (wired to its persisted port when deployed), and publish the gateway so the
		// in-process provision handler can wire a freshly-provisioned module live.
		gwCertPath := ""
		if !workGatewayNoTLS {
			gwCertPath = tlscert.CertPath(workGatewayCertDir)
		}
		provReg := provisionedRegistry()
		gw.SetProvisionedRegistry(provReg)
		provisionedEntries := registerProvisionedModuleRoutes(gw)
		// The backfill above has now run, so this is the first point at which all
		// provisioned integrations are visible to the monitor.
		integrationMonitorState.ensure()
		setProvisionedServiceGateway(gw, workGatewayPort, !workGatewayNoTLS, gwCertPath, workStatusPort)
		// Persist the live gateway facts so an out-of-process CLI/TUI builds a
		// reachable mesh URL and verifies against the real cert (landmines a + b).
		// StatusPort supports the plaintext cert refresh URL. ControlPort lets a
		// separate process refuse module routes into the running control listener.
		if err := writeGatewayFacts(gatewayFacts{Port: workGatewayPort, UseTLS: !workGatewayNoTLS, CertPath: gwCertPath, StatusPort: workStatusPort, ControlPort: runningControlPort, MeshIP: meshIPv4()}); err != nil {
			Log("could not persist gateway facts (out-of-process URL falls back to defaults): %v", err)
		}
		// Watch the registry so a module provisioned via the CLI while this gateway
		// is already running gets wired without a restart (landmine c).
		go watchProvisionedRegistry(ctx, gw, func(provisionedservice.Entry) {
			integrationMonitorState.ensure()
		})

		// Add VPN listener (TLS-wrapped) so the gateway is reachable over tsnet.
		// Bind to the explicit assigned VPN IP (not ":port"); see network.ListenVPN
		// and issue #286.
		if network.IsGlobalConnected() {
			vpnPort := fmt.Sprintf("%d", workGatewayPort)
			rawLn, vpnIP, err := network.ListenVPN("tcp", vpnPort)
			if err != nil {
				// A lost mesh bind takes /vnc, /terminal, and /modules/* off the
				// mesh while the node keeps heartbeating healthy — the silent
				// degradation that hid the control-listener port collision on
				// every node in the fleet (#504). Escalate to an unmissable
				// startup error; keep booting because the LAN listener still
				// works.
				bindErr := gatewayVPNBindErrorMessage(workGatewayPort, err)
				Log("%s", bindErr)
				fmt.Fprintln(os.Stderr, bindErr)
			} else {
				var vpnGwLn net.Listener
				if gwTLSConfig != nil {
					vpnGwLn = tls.NewListener(rawLn, gwTLSConfig)
				} else {
					vpnGwLn = rawLn
				}
				gw.AddListener(vpnGwLn)
				Log("gateway VPN listener on %s:%s", vpnIP, vpnPort)
			}
		}

		// Print route table
		scheme := "https"
		if workGatewayNoTLS {
			scheme = "http"
		}
		listenAddr := fmt.Sprintf("%s:%d", workGatewayBind, workGatewayPort)
		fmt.Printf("   - Gateway: %s://%s\n", scheme, listenAddr)
		fmt.Println("   - Routes:")
		fmt.Printf("     /health, /status, /worker, /ping -> %s (status server)\n", statusAddr)
		fmt.Printf("     /api/screenshot, /api/actions -> %s\n", statusAddr)
		fmt.Printf("     /ssh/authorized-keys     -> %s (SSH key deploy)\n", statusAddr)
		fmt.Printf("     /workflow/...             -> %s (workflow API)\n", statusAddr)
		fmt.Printf("     /v1/embeddings           -> %s (TEI embeddings)\n", embeddingAddr)
		fmt.Printf("     /v1/chat/completions     -> local engine by model\n")
		fmt.Printf("     /vnc/...                 -> %s (websockify)\n", vncAddr)
		fmt.Printf("     /terminal/...            -> %s (terminal)\n", termAddr)
		for _, e := range provisionedEntries {
			target := "dynamic port (not yet deployed)"
			if e.Port > 0 {
				target = fmt.Sprintf("127.0.0.1:%d", e.Port)
			}
			fmt.Printf("     /modules/%s/...  -> %s (provisioned module %q, cap %q)\n", e.Prefix, target, e.Name, e.Capability)
		}

		if len(vpnIPs) > 0 {
			fmt.Printf("   - Gateway VPN: %s://%s:%d\n", scheme, vpnIPs[0], workGatewayPort)
		}

		go func() {
			if err := gw.Start(ctx); err != nil && err != context.Canceled {
				fmt.Fprintf(os.Stderr, "   - Warning: Gateway error: %v\n", err)
			}
		}()
	}

	// Caller-node mesh chat client socket (deny-by-default): lets a listed local
	// user reach a peer's model through this node without mesh access of its own.
	// Needs no gateway; it only reads mesh-chat.yaml from the node config dir.
	meshChatCfgDir := network.GetNodeConfigDir()
	meshChatHandler := newMeshClientHandler(meshGatewayPortFor(loadMeshChatQuiet(meshChatCfgDir)))
	startMeshChatClientSocket(ctx, meshChatCfgDir, meshChatHandler, Log)
	// Per-lane loopback HTTP endpoints (client_http), same lifecycle and handler.
	// They share the reservation handler so a model this node has evicted answers
	// 503/model_held instead of forwarding into a dead peer engine (#2368).
	startMeshChatClientHTTPWithHold(ctx, meshChatCfgDir, meshChatHandler, nil, Log, modelHoldLookup(reservationHandler))

	// Start usage syncer if store is available
	if usageTrack != nil {
		publishFn := createUsagePublishFn(useAPIMode, apiSource, workRedisURL, workRedisPass)
		if publishFn != nil {
			Debug("usage syncer started (60s interval)")
			usageTrack.StartSyncer(ctx, usage.SyncerConfig{PublishFn: publishFn}, func(err error) {
				fmt.Fprintf(os.Stderr, "   - Warning: Usage syncer error: %v\n", err)
			})
		} else {
			Debug("usage syncer: no publish target available (local-only tracking)")
		}
	}

	// Create handlers with optional workspace for file-operation jobs. The node-job
	// handler set (legacy + workflow, plus the privileged AGENT_UPDATE /
	// WHATSAPP_PROVISION registered on the runner below) is built via the shared
	// helper so the control-center TUI registers the exact same set when it is the
	// only worker on the node.
	workPerms := workAppliedPermissions
	// workReceiptSigner / workReceiptNodeID are constructed once above the gateway
	// block (so the borrow serving receipts share the same signer); reused here
	// for the HANDLER-signed path (FILE_INDEX, embedding — via LegacyHandlerOpts)
	// and the RUNNER-signed path (LLM_INFERENCE — via RunnerConfig below).
	nodeJobOpts := nodeJobHandlerOpts{
		Source:         source,
		OrgID:          nodeJobOrgID(),
		NodeID:         headscaleNodeID,
		WorkspaceDir:   wsDir,
		ConfigDir:      workConfigDir,
		PermissionsDir: nodePermissionsDir(),
		BindTickets:    &laneop.BindTickets{},
		IndexesDir:     jobs.IndexesDirFor(network.GetNodeConfigDir()),
		// Injected here (never resolved inside internal/worker) so a worker test
		// never signs with this box's real node identity.
		WorkReceiptSigner:         workReceiptSigner,
		WorkReceiptNodeID:         workReceiptNodeID,
		ReceiptRoutingNodeID:      nodeName,
		AllowReadOutsideWorkspace: resolveAllowReadOutsideWorkspace(),
		AuthorizedRoots:           authorizedRootsResolver(),
		ShellDisabled:             !workPerms.Shell,
		ShellEnabled:              nodeShellEnabled,
		ShellHasPasscode:          nodeHasPasscode,
		ShellVerifyPasscode:       nodePasscodeVerifier,
		DesktopDisabled:           !workPerms.Desktop,
		DesktopEnabled:            nodeDesktopEnabled,
		BrowserEnabled:            nodeBrowserEnabled,
		SetupPostureEnabled:       func() bool { return setupPostureHolds(nodePermissionsDir()) },
		DesktopPasscodeState:      nodePasscodeState,
		ShellPasscodeState:        nodePasscodeState,
		PasscodeThrottle:          nodePasscodeThrottle,
		FilesDisabled:             !workPerms.Files,
		FilesEnabled:              nodeFilesEnabled,
		WorkflowExec:              wfExec,
		HandlerLog:                func(format string, args ...any) { Log(format, args...) },
		PinnedServices:            manifestPinnedServices(workManifest),
		InstanceEnabled:           instanceProvisioningEnabled(workConfigDir),
	}
	handlers, swapMgr := buildNodeJobHandlers(nodeJobOpts)
	startNodeLaneBindSocket(ctx, nodeJobOpts)
	// Published via atomic.Store, not a plain assignment: status-publisher
	// goroutines started earlier in this function may already be calling
	// swapStatsFn's nodeSwapManager.Load() concurrently with this write
	// (citadel-cli#717 review) -- see the nodeSwapManager declaration above.
	nodeSwapManager.Store(swapMgr)

	// Build job record function for usage tracking
	var jobRecordFn func(record usage.UsageRecord)
	if usageStore != nil {
		jobRecordFn = func(record usage.UsageRecord) {
			record.NodeID = nodeName
			if err := usageStore.Insert(record); err != nil {
				Debug("usage insert error: %v", err)
			}
		}
	}

	// Resolve concurrency from flag or auto-detect from GPU count
	maxConcurrency := workMaxConcurrency
	var gpuTracker *worker.GPUTracker
	gpuCount := platform.GetGPUCountSimple()
	if gpuCount > 0 {
		gpuTracker = worker.NewGPUTracker(gpuCount)
		if maxConcurrency == 0 {
			maxConcurrency = gpuCount
		}
	}
	if maxConcurrency == 0 {
		maxConcurrency = 1 // Default: sequential
	}

	// Create runner.
	//
	// ActivityFn routes the runner's per-job and lifecycle log lines to the
	// citadel log file instead of stdout (which the log file does not capture).
	// Before this, those lines were lost during a live node-routing debug
	// (issue #3924/#236); #234 already routed the source's LogFn the same way.
	// State threads the shared introspection metrics so the /agent/* endpoints
	// can report consume/job activity.
	runner := worker.NewRunner(source, handlers, worker.RunnerConfig{
		ClockState:     clockMonitor,
		WorkerID:       workerID,
		NodeID:         headscaleNodeID,
		AgentVersion:   Version,
		Verbose:        true,
		ActivityFn:     func(_ string, msg string) { Log("%s", msg) },
		JobRecordFn:    jobRecordFn,
		MaxConcurrency: maxConcurrency,
		GPUTracker:     gpuTracker,
		State:          workerState,
		// RUNNER-signed dispatched work (LLM_INFERENCE, citadel-cli#1287) signs with
		// the same convergent identity the handler-signed path uses above.
		WorkReceiptSigner: workReceiptSigner,
		WorkReceiptNodeID: workReceiptNodeID,
		// Batched inference limits from citadel.yaml (aceteam-ai/aceteam#16052 C1).
		InferenceConcurrency: manifestInferenceConcurrency(workManifest),
	})
	agentIntake.attach(runner)
	// Publish the runner so the heartbeat's laneActivityFn (running on the
	// already-started status-publisher goroutines) can read its lane activity.
	// Atomic Store paired with the atomic Load in that closure — see the
	// nodeRunner declaration above for why a plain var would race (citadel-cli#908).

	// Add stream writer factory if available
	if streamFactory != nil {
		runner.WithStreamWriterFactory(streamFactory)
	}

	// Register the node-targeted privileged job handlers (AGENT_UPDATE aceteam#4427,
	// WHATSAPP_PROVISION aceteam#4454) on the live runner. They are registered after
	// the runner exists so AGENT_UPDATE can borrow the runner's Drain/ActiveJobs for
	// the "publish result, THEN restart" ordering (mirroring the AutoUpdater below).
	// Shared with the control-center TUI via registerPrivilegedNodeJobHandlers so a
	// control-center-only node handles the same privileged set.
	registerPrivilegedNodeJobHandlers(runner, nodeJobOpts)
	registerWorkReconcileNudge(runner, nodeJobOpts.OrgID, nodeReconcileLoop.Load)
	if workerLockHeld {
		defer startWorkerControl(ctx, source, localControlOrgID, nodeJobOpts)()
	}
	go runLocalFlowCleanupReconciler(ctx, liveLocalFlowDeps(), time.Minute, func(err error) {
		Log("local Flow container cleanup pending: %v", err)
	})
	// Publish only after every handler is registered so heartbeats expose one
	// complete immutable set, never a partial capability advertisement.
	startStatusPublisherAfterRunner(&nodeRunner, runner, startStatusPublisher)

	// Start the self-heal liveness monitor (issue #548). It is the backstop for a
	// consumption-wedged worker that the per-job watchdog can't catch (a wedge
	// outside a handler, or a build with the watchdog disabled): it watches the
	// shared workerState and, on a clear loss of forward progress, exits non-zero
	// so systemd restarts the process clean. No-op if disabled (WORKER_SELF_HEAL).
	if monitor := worker.NewLivenessMonitor(workerState, runner.IsDraining, func(level, msg string) { Log("%s", msg) }); monitor != nil {
		monitor.SetRestartFence(runner.FenceIntakeForRecovery)
		bindWorkPlatformRecovery(useAPIMode, monitor, platformRedials, runner.TryIdleRestart)
		go monitor.Run(ctx)
	}

	// Run the worker. The refresh closure flips the heartbeat auto_update
	// snapshot to "periodic" mode and keeps its policy/outcome fields current
	// (citadel-cli#1134); it only runs when this process actually owns a periodic
	// updater (worker lock held), so a non-owner keeps the seeded "unavailable".
	if err := runWorkerWithAutoUpdater(ctx, workerLock, workAutoUpdatePolicyInputs(), runner, workAutoUpdateLog, autoUpdateRuntime{
		refresh: func() {
			nodeAutoUpdateReport.Store(buildAutoUpdateSnapshot(workAutoUpdatePolicyInputs(), "periodic", update.InspectSelfUpdateCapability()))
		},
	}); err != nil {
		if err != context.Canceled {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	}
}

// startStatusPublisherAfterRunner establishes the startup ordering contract:
// the publisher's synchronous initial heartbeat can only run after the runner
// (and therefore its complete dispatchable job-type set) is visible.
func startStatusPublisherAfterRunner(nodeRunner *atomic.Pointer[worker.Runner], runner *worker.Runner, start func()) {
	nodeRunner.Store(runner)
	if start != nil {
		start()
	}
}

// startedService records a managed service that this worker actually started
// (as opposed to one that was already running when the worker booted). It is
// used to tear down only what we launched on graceful shutdown, mirroring how
// the co-browse manager stops only the Chromium process it spawned.
type startedService struct {
	name string
	// composePath is set for docker/compose services; empty for native services.
	composePath string
	native      bool
}

// startManagedServices starts all services defined in the manifest and returns
// the subset it actually started (so callers can tear those down on shutdown).
//
// It honors ctx cancellation: if the worker is shutting down mid-startup (e.g.
// vLLM is still pulling an image), it stops launching the remaining services
// instead of orphaning a long-running goroutine. Per-service failures are
// logged as warnings and never abort the sequence — a heavy service that fails
// to come up must not block the rest, and the status collector reports actual
// container state regardless of start ordering.
//
// This function may block for a long time (image pulls, model loads). Callers
// that must not gate job-stream subscription on service readiness should invoke
// it from a background goroutine (see runWork). The old blocking behavior is
// still available via --wait-services.
func startManagedServices(ctx context.Context, gpuCount ...func() int) []startedService {
	probe := platform.NvidiaGPUCountForCompose
	if len(gpuCount) > 0 {
		probe = gpuCount[0]
	}
	return startManagedServicesForHost(ctx, probe, internalServices.IsNativeServiceServing, startNativeServiceWithOwnership)
}

// Native observations and launch are injected together so boot admission can
// be tested without probing an endpoint or starting an engine.
func startManagedServicesForHost(ctx context.Context, probe func() int, nativeServing func(string) bool, nativeStart func(string, string) (bool, error), adoption ...func(string) (string, bool)) []startedService {
	adopt := adoptExternalEngineForStart
	if len(adoption) > 0 {
		adopt = adoption[0]
	}
	sampled, count := false, -1
	once := func() int {
		if !sampled {
			if probe != nil {
				count = probe()
			}
			sampled = true
		}
		return count
	}
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		// No manifest found - this is fine, just skip service startup
		return nil
	}

	if len(manifest.Services) == 0 {
		return nil
	}

	fmt.Printf("--- Starting %d service(s) ---\n", len(manifest.Services))

	var started []startedService
	failed, skipped := 0, 0
	for _, service := range manifest.Services {
		// Stop launching further services once shutdown has been requested so a
		// slow startup goroutine unwinds promptly instead of racing teardown.
		if ctx.Err() != nil {
			fmt.Println("   - Service startup interrupted by shutdown")
			break
		}
		// An earlier start in this pass may have preempted this service:
		// decide from the manifest on disk, not the snapshot.
		manifest, service = refreshManifestService(configDir, manifest, service)

		// Honor a durable "stopped" marker: a service a remote MODULE_SET set to
		// stopped stays installed but must NOT be composed up on boot, or the stop
		// would silently come back on the next `citadel work` restart (aceteam#5280).
		if serviceStartDisabled(service) {
			skipped++
			fmt.Printf("   - Skipping stopped service: %s (desired_status: stopped)\n", service.Name)
			continue
		}
		// A service GPU admission preempted stays down while its preemptor
		// holds the GPU; it is restarted when the preemptor stops.
		if by, held := servicePreemptionHeld(manifest, service); held {
			skipped++
			fmt.Printf("   - Skipping preempted service: %s (GPU held by %s)\n", service.Name, by)
			continue
		}

		serviceType := determineServiceType(service)

		// On macOS, skip NVIDIA/docker-only engines (vLLM, SGLang, llama.cpp-CUDA)
		// instead of surfacing a "Cannot connect to the Docker daemon" error that
		// reads like a broken node (issue #608). Gated on the service resolving to
		// the docker runtime, so a native engine install is unaffected: only the
		// unsupported CUDA-image docker fallback is suppressed. Native ollama is the
		// supported local-inference path on macOS.
		if serviceType == internalServices.ServiceTypeDocker &&
			skipEngineOnDarwin(runtime.GOOS, service.Name, forceGPUEngines()) {
			skipped++
			fmt.Printf("   - Skipping %s on macOS: needs an NVIDIA GPU and Docker (use native ollama for local inference)\n", service.Name)
			continue
		}

		if serviceType == internalServices.ServiceTypeDocker {
			if reason := gpuStartRefusal(service.Name, once); reason != "" {
				if _, allow := status.AdoptableExternalEnginePort(service.Name); !allow || composeProjectOverride() != "" {
					skipped++
					fmt.Printf("   - %s\n", reason)
					continue
				}
				fullComposePath, err := platform.ValidatePathWithinDir(configDir, service.ComposeFile)
				if err == nil {
					err = withLocalServiceStartGuard(configDir, service.Name, func() error {
						return startServiceForHostUnattended(service.Name, fullComposePath, once, adopt)
					})
				}
				var unavailable *cudaServiceUnavailableError
				switch {
				case errors.As(err, &unavailable):
					skipped++
					fmt.Printf("   - %s\n", reason)
				case err != nil:
					failed++
					fmt.Fprintf(os.Stderr, "     Error: %s: %v\n", service.Name, err)
				default:
					// Adoption observes an existing engine; this worker does not
					// own its lifetime and must not add it to managed teardown.
					fmt.Printf("   - %s is already running\n", service.Name)
				}
				continue
			}
		}

		if serviceType == internalServices.ServiceTypeNative {
			launched := false
			fmt.Printf("   - Starting %s (native)...\n", service.Name)
			warnIfOllamaPolicyIgnoredNative(service)
			if err := withLocalServiceStartGuard(configDir, service.Name, func() error {
				if nativeServing(service.Name) {
					return nil
				}
				if reason := gpuStartRefusal(service.Name, once); reason != "" {
					return fmt.Errorf("cannot start %s", reason)
				}
				var err error
				launched, err = nativeStart(service.Name, configDir)
				return err
			}); err != nil {
				var refused *jobs.GPUAdmissionError
				if errors.As(err, &refused) {
					skipped++
					fmt.Printf("   - Not starting %s: %v\n", service.Name, err)
					continue
				}
				failed++
				fmt.Fprintf(os.Stderr, "     Error: %s: %v\n", service.Name, err)
				continue
			}
			if launched {
				started = append(started, startedService{name: service.Name, native: true})
			}
		} else {
			// Validate that compose file path stays within config directory (prevent path traversal)
			fullComposePath, err := platform.ValidatePathWithinDir(configDir, service.ComposeFile)
			if err != nil {
				failed++
				fmt.Fprintf(os.Stderr, "     Error: %s: invalid compose file path: %v\n", service.Name, err)
				continue
			}
			fmt.Printf("   - Starting %s...\n", service.Name)
			launched := false
			if err := withLocalServiceStartGuard(configDir, service.Name, func() error {
				return startServiceForHostUnattended(service.Name, fullComposePath, once, adopt, func() { launched = true })
			}); err != nil {
				// A GPU admission refusal leaves this one service down by
				// design: a skip, not a failure.
				// So is a GPU the engine's build does not support.
				var refused *jobs.GPUAdmissionError
				var unavailable *cudaServiceUnavailableError
				if errors.As(err, &refused) || errors.As(err, &unavailable) {
					skipped++
					fmt.Printf("   - Not starting %s: %v\n", service.Name, err)
					continue
				}
				failed++
				fmt.Fprintf(os.Stderr, "     Error: %s: %v\n", service.Name, err)
				continue
			}
			if launched {
				started = append(started, startedService{name: service.Name, composePath: fullComposePath})
			}
		}
		fmt.Printf("   - %s is running\n", service.Name)
	}

	if ctx.Err() == nil {
		restoreStaleGPUPreemptions(configDir)
	}

	fmt.Printf("--- Service startup: %d started, %d failed, %d skipped ---\n", len(started), failed, skipped)
	return started
}

// startFootprintSampler launches the background footprint sampler goroutine
// (issue #422) unless it is disabled via --no-footprint or a non-positive
// CITADEL_FOOTPRINT_INTERVAL. The service list is taken from the manifest (the
// status collector is constructed with a nil service list, so it is not a usable
// source here), and the container engine is the selected runtime's engine binary
// so podman nodes sample podman, not a hardcoded docker.
func startFootprintSampler(ctx context.Context, nodeName string, manifest *CitadelManifest) {
	if workNoFootprint {
		Debug("footprint sampler disabled (--no-footprint)")
		return
	}
	interval, enabled := footprint.IntervalFromEnv()
	if !enabled {
		Debug("footprint sampler disabled (CITADEL_FOOTPRINT_INTERVAL<=0)")
		return
	}

	nodeDir, err := platform.DefaultNodeDir("")
	if err != nil {
		fmt.Fprintf(os.Stderr, "   - Warning: footprint sampler disabled (no node dir): %v\n", err)
		return
	}

	var serviceNames []string
	if manifest != nil {
		for _, svc := range manifest.Services {
			serviceNames = append(serviceNames, svc.Name)
		}
	}

	energy := resolveEnergySampling()
	cfg := footprint.Config{
		NodeID:         nodeName,
		Services:       serviceNames,
		EngineBin:      catalog.SelectContainerRuntime().EngineBin,
		Dir:            footprint.DefaultDir(nodeDir),
		Interval:       interval,
		RetentionDays:  footprint.RetentionFromEnv(),
		EnergySampling: energy,
		Logf:           func(format string, args ...any) { Log(format, args...) },
	}
	go footprint.Run(ctx, cfg)
	energyLabel := "off"
	if energy {
		energyLabel = "on"
	}
	fmt.Printf("   - Footprint sampler: every %s (energy %s) → %s\n", interval, energyLabel, cfg.Dir)
}

// resolveEnergySampling decides whether the footprint sampler records the
// per-request energy estimate (aceteam#6635). Default OFF. Precedence: the
// CITADEL_ENERGY_SAMPLING env var wins when set (truthy enables, anything else
// disables); otherwise the node's persisted energy.yaml toggle applies, which the
// platform can set via APPLY_DEVICE_CONFIG.
func resolveEnergySampling() bool {
	if raw := strings.TrimSpace(os.Getenv("CITADEL_ENERGY_SAMPLING")); raw != "" {
		return update.IsTruthy(raw)
	}
	return config.LoadEnergy(platform.ConfigDir()).SamplingEnabled
}

// resolveEgressRelay decides whether `citadel work` starts the on-node SOCKS5
// egress relay listener (citadel #787). Default OFF. Precedence: the
// CITADEL_EGRESS_RELAY env var wins when set (truthy enables, anything else
// disables); otherwise the node's persisted egress-relay.yaml toggle applies,
// which the platform can set via APPLY_DEVICE_CONFIG or an operator via
// 'citadel egress-relay enable'. Reads from network.GetNodeConfigDir() -- the
// machine-convergent directory, not platform.ConfigDir() -- so this agrees
// with the CLI and the local MCP tool regardless of which invocation context
// wrote it (see internal/jobs.applyEgressRelayConfig's doc comment for why
// that distinction matters here, and for why the actual config-dir
// resolution is NOT exercised directly in a test -- see
// resolveEgressRelayFrom below).
func resolveEgressRelay() bool {
	return resolveEgressRelayFrom(network.GetNodeConfigDir())
}

// resolveEgressRelayFrom is resolveEgressRelay's pure core, parameterized by
// configDir. Split out so it is hermetically testable: network.GetNodeConfigDir()
// resolves to a MACHINE-GLOBAL path (via /etc/citadel/config.yaml when
// present) that a test's $HOME override cannot redirect, so a test must never
// call resolveEgressRelay() itself when asserting a config-file-driven
// result -- doing so risks reading (or, transitively through a seeding
// SaveEgressRelay call, WRITING) a real node's actual config directory on a
// machine that happens to run one.
func resolveEgressRelayFrom(configDir string) bool {
	if raw := strings.TrimSpace(os.Getenv("CITADEL_EGRESS_RELAY")); raw != "" {
		return update.IsTruthy(raw)
	}
	return config.LoadEgressRelay(configDir).Enabled
}

// resolveEgressAllowLAN decides whether the egress relay's LAN/mesh
// destination deny-list is disabled. Same precedence/config-dir reasoning as
// resolveEgressRelay.
func resolveEgressAllowLAN() bool {
	return resolveEgressAllowLANFrom(network.GetNodeConfigDir())
}

// resolveEgressAllowLANFrom is resolveEgressAllowLAN's pure core. See
// resolveEgressRelayFrom's doc comment for why tests must use this, not
// resolveEgressAllowLAN, to assert a config-file-driven result.
func resolveEgressAllowLANFrom(configDir string) bool {
	if raw := strings.TrimSpace(os.Getenv("CITADEL_EGRESS_ALLOW_LAN")); raw != "" {
		return update.IsTruthy(raw)
	}
	return config.LoadEgressRelay(configDir).AllowLAN
}

// agentsProbeDisabled reports whether the S2 vendor-agents probe is turned OFF
// (aceteam #8993). Default ON: a default-OFF probe would make node_agents_list
// report "disabled" for the whole fleet until operators opt in, defeating S2's
// purpose, and the probe is read-only with dropped privileges. The kill switch
// CITADEL_AGENTS_PROBE set to any falsey value (0/false/no/off) disables it,
// mirroring WORKER_SELF_HEAL's falsey-to-disable shape.
func agentsProbeDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CITADEL_AGENTS_PROBE"))) {
	case "0", "false", "no", "off":
		return true
	default:
		return false
	}
}

// agentsProbeInterval resolves the periodic vendor-agents refresh interval
// (aceteam #8993 S2). Default 1h; CITADEL_AGENTS_PROBE_INTERVAL_SECONDS overrides
// it, and 0 disables the timer (startup + on-demand ?refresh=1 only). A refresh
// execs up to four vendor `--version`s (some of which run an update check), so an
// hour of staleness is the deliberate tradeoff — auth state changes on human
// timescales and ?refresh=1 covers "I just logged in, check again".
func agentsProbeInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv("CITADEL_AGENTS_PROBE_INTERVAL_SECONDS"))
	if raw == "" {
		return time.Hour
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return time.Hour
	}
	return time.Duration(n) * time.Second
}

// agentsProbeResolver returns the target-user resolver the probe service runs on
// each probe (aceteam #8993 S2). The manifest's agents_probe_user override is
// captured ONCE here (the manifest is loaded once at boot and does not change
// without a worker restart); the machine-convergent node-dir owner
// (network.GetStateDir/GetNodeConfigDir, NOT the invoker-scoped platform.ConfigDir),
// SUDO_USER, and the process uid are re-read on EVERY run, so a mid-lifetime
// ownership/identity change is observed.
func agentsProbeResolver(m *CitadelManifest) func() (agentsprobe.Target, error) {
	configuredUser := ""
	if m != nil {
		configuredUser = m.AgentsProbeUser
	}
	return func() (agentsprobe.Target, error) {
		return agentsprobe.ResolveTargetUserForNode(agentsprobe.ResolveInputs{
			ConfiguredUser: configuredUser,
			StateDir:       network.GetStateDir(),
			NodeConfigDir:  network.GetNodeConfigDir(),
			SudoUser:       os.Getenv("SUDO_USER"),
			ProcessUID:     os.Getuid(),
		})
	}
}

// sensitiveCapabilityPasscodeWarning returns a single warning line when a
// passcode-gated remote-access surface (console/desktop/files/shell,
// aceteam#6524) is enabled but no node passcode is configured, or "" when
// there is nothing to warn about. Every one of these surfaces already fails
// closed without a passcode (config.Permissions.VerifyPasscode), so this is
// not itself a functional bug -- but a surface that is enabled, unreachable,
// and reports no local signal is exactly the "broken while reporting green"
// failure mode citadel#753 exists to close. Kept pure (permissions in, string
// out) so it is testable without starting a worker.
//
// Shell is included (citadel#763): internal/jobs/shell_command.go gates an
// enabled Shell handler on VerifyPasscode exactly like Console/Desktop/Files,
// so this warning must name it too.
func sensitiveCapabilityPasscodeWarning(perms *config.Permissions) string {
	if perms == nil || perms.HasPasscode() {
		return ""
	}
	var enabled []string
	if perms.Console {
		enabled = append(enabled, "Console")
	}
	if perms.Desktop {
		enabled = append(enabled, "Desktop")
	}
	if perms.Browser && perms.SetupPosture == "" {
		enabled = append(enabled, "Browser")
	}
	if perms.Files {
		enabled = append(enabled, "Files")
	}
	if perms.Shell {
		enabled = append(enabled, "Shell")
	}
	if len(enabled) == 0 {
		return ""
	}
	return fmt.Sprintf("   - ⚠️ %s enabled but no node passcode is set: remote access stays blocked until one is set (run 'citadel passcode set')",
		strings.Join(enabled, "/"))
}

// stopManagedServices tears down services this worker started, mirroring the
// co-browse manager teardown: it stops the containers/processes we launched but
// preserves their data (docker compose down WITHOUT -v keeps model-cache
// volumes; native stops leave any on-disk state). Services that were already
// running when the worker booted are not in the list and are left untouched.
func stopManagedServices(started []startedService) {
	stopManagedServicesWith(started, internalServices.StopNativeService, stopServiceByCompose)
}

// Inject only the final stop operations so lifetime ownership can be exercised
// from boot through shutdown without touching an actual engine.
func stopManagedServicesWith(started []startedService, stopNative func(string) error, stopCompose func(string, bool) error) {
	if len(started) == 0 {
		return
	}
	fmt.Printf("   - Stopping %d managed service(s)...\n", len(started))
	// Reverse order for graceful shutdown, matching `citadel stop`.
	for i := len(started) - 1; i >= 0; i-- {
		svc := started[i]
		if svc.native {
			if err := stopNative(svc.name); err != nil {
				fmt.Fprintf(os.Stderr, "   - Warning: stop %s: %v\n", svc.name, err)
			}
			continue
		}
		if err := stopCompose(svc.composePath, false); err != nil {
			fmt.Fprintf(os.Stderr, "   - Warning: stop %s: %v\n", svc.name, err)
		}
	}
}

// shellQueueName returns the shared per-org shell command queue name.
// Untargeted jobs dispatched by platform MCP tools (terminal_exec, code_read,
// etc.) are enqueued to this queue using the pattern jobs:v1:shell:org_{org_id}.
// Every online worker in the org consumes it, so any of them may claim a job.
func shellQueueName(orgID string) string {
	return fmt.Sprintf("jobs:v1:shell:org_%s", orgID)
}

// appendUniqueQueues appends each queue in extra to base, skipping any already
// present, and returns the combined slice preserving order. Used to merge the
// GPU inference queues into the API-mode queue list without duplicating whatever
// worker-config already returned.
func appendUniqueQueues(base, extra []string) []string {
	seen := make(map[string]bool, len(base))
	for _, q := range base {
		seen[q] = true
	}
	for _, q := range extra {
		if !seen[q] {
			seen[q] = true
			base = append(base, q)
		}
	}
	return base
}

// missingQueues returns desired entries absent at boot, preserving order and
// de-duplicating. The reconciler uses this to set its initial joined state.
func missingQueues(desired, existing []string) []string {
	have := make(map[string]bool, len(existing))
	for _, q := range existing {
		have[q] = true
	}
	seen := make(map[string]bool, len(desired))
	var missing []string
	for _, q := range desired {
		if q == "" || have[q] || seen[q] {
			continue
		}
		seen[q] = true
		missing = append(missing, q)
	}
	return missing
}

// meetingQueueName returns the org-scoped meeting-notetaker tag queue name.
// The backend dispatches MEETING_JOIN jobs to this per-org tag queue; the bare
// jobs:v1:tag:meeting queue is rejected server-side to prevent cross-org meeting
// dispatch (aceteam-ai/aceteam#5098). The string MUST stay byte-for-byte
// identical to the Python dispatch helper.
func meetingQueueName(orgID string) string {
	return fmt.Sprintf("jobs:v1:tag:meeting:org_%s", orgID)
}

// hasCapabilityTag reports whether the resolved capability tags contain the
// given tag. Used to gate optional queue subscriptions on the node actually
// advertising the matching capability.
func hasCapabilityTag(tags []string, tag string) bool {
	for _, t := range tags {
		if t == tag {
			return true
		}
	}
	return false
}

// nodeQueueName returns the per-node shell stream name for node-targeted jobs.
//
// Node-targeted MCP jobs (terminal_exec, code_*, file reads, node attachments)
// must run on a specific node, identified by its Headscale numeric node ID.
// The platform dispatcher routes such jobs to this stream so only the intended
// worker can claim them, instead of any greedy peer on the shared shell stream
// (issue #3914). The name is namespaced under the org's shell stream and MUST
// stay byte-for-byte identical to the Python build_node_queue helper:
//
//	jobs:v1:shell:org_{org_id}:node:{node_id}
func nodeQueueName(orgID, nodeID string) string {
	return fmt.Sprintf("jobs:v1:shell:org_%s:node:%s", orgID, nodeID)
}

// nodeWakeChannel returns the per-node Pub/Sub wake channel for push-based
// dispatch (issue #7270). The backend PUBLISHes a nudge here right after XADDing
// a targeted job to this node's per-node stream, and the worker subscribes so it
// drains that stream immediately instead of waiting out its ~5s poll block.
//
// Keyed by the Headscale numeric node ID alone (globally unique across the
// fabric), so it is org-agnostic — this literal MUST match the backend's
// utils.queue_names.build_node_wake_channel (guarded by TestNodeWakeChannel and
// a sibling test in the aceteam repo, since the two repos cannot share a
// constant).
func nodeWakeChannel(nodeID string) string {
	return fmt.Sprintf("wake:v1:node:%s", nodeID)
}

// getWorkHostname returns the hostname to use for VPN reconnection.
// Prefers the --node-name flag, then CITADEL_NODE_NAME env, then OS hostname.
func getWorkHostname() string {
	if uid := loadLoginNodeUID(); uid != "" {
		return servingIdentityHostname(uid, "")
	}
	if workNodeName != "" {
		return workNodeName
	}
	if envName := os.Getenv("CITADEL_NODE_NAME"); envName != "" {
		return envName
	}
	hostname, _ := os.Hostname()
	if hostname == "" {
		return "citadel-node"
	}
	return hostname
}

// getRedisURLFromConfig reads the Redis URL from the device/org config.
// Returns empty string if not configured. Currently unused (kept for API
// compatibility), but wired through getDeviceConfigFromFile like every other
// reader (citadel-cli#845) rather than reading platform.ConfigDir() directly.
func getRedisURLFromConfig() string {
	if dc := getDeviceConfigFromFile(); dc != nil {
		return dc.RedisURL
	}
	return ""
}

// resolveWorkspaceDir returns the sandbox directory for file-operation handlers.
// Priority: --workspace flag > CITADEL_WORKSPACE env > ~/citadel-node/workspace default.
// Returns empty string if the directory cannot be resolved or created.
func resolveWorkspaceDir() string {
	dir := workspaceDirPath()
	if dir == "" {
		return ""
	}
	// Ensure the directory exists.
	if err := os.MkdirAll(dir, 0755); err != nil {
		fmt.Fprintf(os.Stderr, "   - Warning: cannot create workspace dir %s: %v\n", dir, err)
		return ""
	}
	// Resolve to absolute path (handles relative flag values).
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}

// workspaceDirPath preserves flag/env/default precedence without filesystem
// effects, allowing fixture selection to be checked before directory creation.
func workspaceDirPath() string {
	dir := workWorkspaceDir
	if dir == "" {
		dir = os.Getenv("CITADEL_WORKSPACE")
	}
	if dir == "" {
		home, err := platform.HomeDir("")
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, "citadel-node", "workspace")
	}
	return dir
}

// exportWorkspaceEnv writes the resolved --workspace flag into the process
// environment as an absolute CITADEL_WORKSPACE (aceteam-ai/citadel-cli#2067).
// Env readers downstream (internal/status composeWorkspaceEnv, internal/jobs
// llamacpp model swap) see exactly the workspace this worker resolves; with no
// flag the operator's ambient CITADEL_WORKSPACE is left untouched, matching
// workspaceDirPath's precedence.
func exportWorkspaceEnv() {
	if workWorkspaceDir == "" {
		return
	}
	dir := workWorkspaceDir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	_ = os.Setenv("CITADEL_WORKSPACE", dir)
}

// workspaceDirPathAbs is workspaceDirPath resolved to an absolute path with NO
// filesystem effects: no MkdirAll, no stderr warning (aceteam-ai/citadel-cli
// #2067). Read-only health probes (compose `ps`, container state checks) must
// use this: materializing the workspace directory from a probe is a side
// effect, and the resolution-failure warning is noise on a read-only path.
func workspaceDirPathAbs() string {
	dir := workspaceDirPath()
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}

// newAutoStopReconciler builds the config-gated auto-stop-when-idle reconciler
// (citadel #416), or returns nil when the operator has not opted in
// (SERVICE_AUTO_STOP_WHEN_IDLE unset/false) so the feature adds zero cost by
// default. When enabled, it wires a stop dispatcher that routes each idle
// candidate to the correct lifecycle: manifest/embedded services via the same
// compose "down" a SERVICE_STOP job takes, and catalog apps via the apps
// package's docker-stop. Covering both is deliberate: the idle GPU hog is often
// a catalog app (the #421 diffusers case), which a service-only path would
// silently fail to evict.
//
// A service with its own idle_unload_after (citadel-cli#2884) is unloaded
// after that window even with the node-wide gate off; only those services are
// then touched. The values are read from the manifest at worker start.
func newAutoStopReconciler(manifest *CitadelManifest) *status.AutoStopReconciler {
	enabled := status.AutoStopEnabled()
	unload, errs := manifestIdleUnloadThresholds(manifest)
	for _, err := range errs {
		fmt.Fprintf(os.Stderr, "   - Idle unload: %v (left off)\n", err)
	}
	if !enabled && len(unload) == 0 {
		return nil
	}
	configDir := platform.ConfigDir()
	wsDir := resolveWorkspaceDir()
	svcHandler := jobs.NewServiceHandlerWithWorkspace(configDir, wsDir)

	stop := func(c status.IdleCandidate) error {
		switch c.Kind {
		case status.EntityApp:
			return apps.Stop(context.Background(), apps.ExecRunner{}, c.Name)
		default:
			return svcHandler.StopServiceByName(c.Name)
		}
	}
	logFn := func(level, format string, args ...any) {
		if level == "warning" {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		} else {
			fmt.Printf(format+"\n", args...)
		}
	}
	r := status.NewAutoStopReconciler(enabled, status.AutoStopThresholdSeconds(), stop, logFn).WithIdleUnload(unload)
	if enabled {
		fmt.Printf("   - Auto-stop-when-idle: ENABLED (threshold %ds)\n", status.AutoStopThresholdSeconds())
	}
	names := make([]string, 0, len(unload))
	for name := range unload {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fmt.Printf("   - Idle unload: %s after %ds idle\n", name, unload[name])
	}
	return r
}

// manifestIdleUnloadThresholds collects the services' idle_unload_after
// values (citadel-cli#2884), dropping pinned services. Nil-safe.
func manifestIdleUnloadThresholds(m *CitadelManifest) (map[string]int64, []error) {
	if m == nil {
		return nil, nil
	}
	values := map[string]string{}
	for _, svc := range m.Services {
		if svc.IdleUnloadAfter != "" {
			values[svc.Name] = svc.IdleUnloadAfter
		}
	}
	if len(values) == 0 {
		return nil, nil
	}
	return status.IdleUnloadThresholds(values, manifestPinnedServices(m))
}

// newCacheGCReconciler builds the config-gated P5 disk-pressure GC
// reconciler (citadel #682 P5, design doc §10), or returns nil when the
// operator has not opted in (CITADEL_CACHE_GC unset/false) -- mirroring
// newAutoStopReconciler's shape exactly: a disabled node registers nothing
// and pays zero cost, rather than a per-tick no-op (the #612
// "missingQueues" lesson).
func newCacheGCReconciler(manifest *CitadelManifest) *jobs.CacheGCReconciler {
	if !jobs.CacheGCEnabled() {
		return nil
	}
	logFn := func(level, format string, args ...any) {
		if level == "warn" || level == "warning" {
			fmt.Fprintf(os.Stderr, format+"\n", args...)
		} else {
			fmt.Printf(format+"\n", args...)
		}
	}
	r := jobs.NewCacheGCReconciler(manifestPinnedModels(manifest), logFn)
	fmt.Println("   - Cache GC (disk-pressure eviction): ENABLED")
	return r
}

// cacheIndexMarkUsedReconciler is the "resident-implies-used" v1 LRU signal
// (citadel #682 P2a, design doc §8.1): on every heartbeat tick it marks the
// models each RUNNING engine is currently serving as recently used in the
// cache index. Debounced internally by Store.MarkUsed's own flush-gap, so
// this is safe to call on every ~30s tick -- the existing OnStatus fan-out
// (#612/#416 precedent), no new sweep. A no-op when the cache index was
// never initialized (jobs.CacheIndexStore() returns nil -- see its doc
// comment) or when a service's name is not a services.EngineCacheDirs
// member (catalog apps, third-party modules -- out of scope for this
// signal, same boundary the cache index itself uses throughout).
//
// Per-request touch fidelity (via status.RecordEngineRequest's call sites)
// is a documented, deferred refinement (design doc §8.7 Q3) -- this v1
// heartbeat-granularity signal is coarse (residency, not requests) but
// strictly truthful in the direction GC needs: a model being actively
// served is never allowed to look cold.
//
// Largely INERT for llamacpp/bonsai today, named explicitly so nobody later
// reads "resident-implies-used is wired" as "works for every engine": this
// calls store.MarkUsed(ec.Dir, model, ...) with the model string the
// engine's own /v1/models reports (svc.Models), but a gguf-dir pull entry
// for llamacpp is keyed by REPO ID (e.g. "TheBloke/X-GGUF" --
// recordLlamaCppCacheIndexEntry, internal/jobs/model_cache_pull.go), not by
// the served model name -- so this MarkUsed call essentially never matches
// an existing entry and silently no-ops (Store.MarkUsed's documented
// contract: it never fabricates an entry). Bonsai matches by construction
// (its one entry IS keyed by the served filename), and hf-hub entries
// (vllm/sglang/...) match because their key IS the served model id. This
// degrades gracefully, not incorrectly: LeastRecentlyUsed's PulledAt
// fallback (cacheindex.go) is exactly the "no LastUsed signal" case this
// produces for llamacpp, so a future P5 GC still orders it sanely, just
// less precisely. Fixing this needs a served-model -> repo-id resolution
// this reconciler does not have; a documented follow-up, not part of P2a.
func cacheIndexMarkUsedReconciler(s *status.NodeStatus) {
	if s == nil {
		return
	}
	store := jobs.CacheIndexStore()
	if store == nil {
		return
	}
	now := time.Now()
	for _, svc := range s.Services {
		if svc.Status != status.ServiceStatusRunning || len(svc.Models) == 0 {
			continue
		}
		ec, ok := services.EngineCacheDirs[svc.Name]
		if !ok {
			continue
		}
		for _, model := range svc.Models {
			store.MarkUsed(ec.Dir, model, now)
		}
	}
}

// resolveAllowReadOutsideWorkspace returns whether read-only file handlers may
// access paths outside the workspace sandbox.
// Priority: --allow-read-outside-workspace flag > CITADEL_ALLOW_READ_OUTSIDE_WORKSPACE env.
func resolveAllowReadOutsideWorkspace() bool {
	if workAllowReadOutsideWorkspace {
		return true
	}
	v := os.Getenv("CITADEL_ALLOW_READ_OUTSIDE_WORKSPACE")
	return v == "true" || v == "1"
}

// nodeIsServingModels reports whether this node is currently running a managed
// serving engine (vllm / ollama / llamacpp / bonsai), including a natively run
// ollama. It drives the non-GPU inference-queue subscription (citadel-cli#606):
// an Apple Silicon node running ollama has no discrete GPU but CAN serve, so it
// must consume jobs:v1:gpu-general. status.DiscoverLocalEngines does the same
// docker + native running-check the heartbeat uses, so this sees exactly what
// the fabric sees. Bounded so a slow/hung engine can never stall worker startup;
// on timeout it reports false (fail-safe: no extra queue subscription).
func nodeIsServingModels(ctx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return len(status.DiscoverLocalEngines(probeCtx)) > 0
}

// workerLivenessFrom projects a WorkerSnapshot onto the heartbeat-facing
// liveness payload. Extracted from the closure in runWork so the projection is
// testable on its own: it is a hand-maintained field-by-field copy between two
// structs that evolve independently, which is exactly the kind of mapping that
// silently loses a field when one side gains one.
func workerLivenessFrom(snap worker.WorkerSnapshot) *status.WorkerLiveness {
	return &status.WorkerLiveness{
		Queues:                 append([]string(nil), snap.Queues...),
		Consuming:              snap.Consuming,
		LastJobConsumedAt:      snap.LastJobAt,
		LastPollAt:             snap.LastPollAt,
		PlatformOKAt:           snap.PlatformOKAt,
		PlatformFailingSince:   snap.PlatformFailingSince,
		PlatformLastOutcome:    string(snap.PlatformLastOutcome),
		PlatformLastHTTPStatus: snap.PlatformLastHTTPStatus,
		RateLimitedSince:       snap.RateLimitedSince,
		LastRetryAfterSeconds:  snap.LastRetryAfterSeconds,
		InFlight:               snap.InFlight,
		Processed:              snap.Processed,
		Failed:                 snap.Failed,
		IdentityUnresolved:     snap.IdentityUnresolved,
	}
}

// swapStatsFrom projects a worker.SwapStats onto the heartbeat-facing
// status.SwapActivity payload (citadel-cli#717). Extracted like
// workerLivenessFrom above so the hand-maintained field-by-field mapping
// between the two independently-evolving structs is testable on its own.
//
// Recent is mirrored in full (bounded by swap_ledger.go's swapRecordsKept=64
// and pruned to the trailing rate window), matching worker.SwapStats' own
// doc comment: the counters ARE the #717 ask, but the records exist so a "why
// is this node slow" question has an answer instead of a number, and that
// reasoning applies just as much on the heartbeat as it does to the
// ObserveSwap log line. Only a node with heavy swap churn pays for a larger
// payload -- the same condition an operator most wants the detail for.
func swapStatsFrom(stats worker.SwapStats) *status.SwapActivity {
	activity := &status.SwapActivity{
		SwapsPerHour:         stats.SwapsPerHour,
		EvictingSwapsPerHour: stats.EvictingSwapsPerHour,
		MaxEvictingPerHour:   stats.MaxEvictingPerHour,
	}
	if len(stats.Recent) > 0 {
		activity.Recent = make([]status.SwapRecord, len(stats.Recent))
		for i, r := range stats.Recent {
			activity.Recent[i] = status.SwapRecord{
				Backend: r.Backend,
				Model:   r.Model,
				// Copied rather than aliased: r.Evicted is already an
				// independent slice by the time it reaches here (swap.go's
				// swapRecord builds it via append([]string(nil), ...)), so
				// this is redundant today, not required for correctness --
				// but it removes any future dependence on that internal
				// invariant holding.
				Evicted:   append([]string(nil), r.Evicted...),
				StartedAt: r.StartedAt,
				Wait:      r.Wait,
				Outcome:   r.Outcome,
				Pulled:    r.Pulled,
			}
		}
	}
	return activity
}

// reconcileHealthFrom projects a reconcile.HealthState onto the
// heartbeat-facing status.ReconcileHealth (citadel-cli#742), mirroring
// swapStatsFrom's split above. Unlike SwapActivity, this mirror is not forced
// by an import cycle (internal/status could import internal/reconcile without
// one) -- it is a deliberate consistency choice, keeping internal/status's
// heartbeat-facing types free of a dependency on the reconcile engine's own
// types, matching the established WorkerLiveness/SwapActivity pattern in this
// codebase. Returns nil when NOT currently refused, so NodeStatus.Reconcile
// stays omitted for the common (healthy) case -- the deliberate difference
// from workerLivenessFrom/swapStatsFrom, which are always non-nil once their
// subsystem is wired regardless of health.
func reconcileHealthFrom(state reconcile.HealthState) *status.ReconcileHealth {
	if !state.Refused {
		return nil
	}
	return &status.ReconcileHealth{
		Refused: true,
		Reason:  state.Reason,
		Since:   state.Since,
		Count:   state.Count,
	}
}

// reservationsFrom projects internal/jobs.ReservationSummary (jobs-local,
// citadel-cli#832) onto internal/status.GPUReservation (the heartbeat-facing
// shape) — the same reason swapStatsFrom exists (citadel-cli#717):
// internal/status cannot import internal/jobs (jobs already imports status),
// so the producing package keeps its own local type and this is the one place
// that translates it. TestReservationShapeParity pins that both shapes carry
// the same fields, so a future field added to one side fails loudly instead of
// silently not appearing on the heartbeat.
func reservationsFrom(list []jobs.ReservationSummary) []status.GPUReservation {
	if len(list) == 0 {
		return nil
	}
	out := make([]status.GPUReservation, len(list))
	for i, r := range list {
		out[i] = status.GPUReservation{
			JobID:           r.JobID,
			EvictedServices: append([]string(nil), r.EvictedServices...),
		}
	}
	return out
}

// laneActivityFrom projects worker.LaneSnapshot (worker-local, citadel-cli#908)
// onto internal/status.LaneActivity (the heartbeat-facing shape) — same reason
// swapStatsFrom/reservationsFrom exist: internal/status cannot import
// internal/worker (worker already imports status), so this is the one place that
// translates it. TestLaneShapeParity pins that both shapes carry the same JSON
// fields, so a future field added to one side fails loudly instead of silently
// not appearing on the heartbeat.
func laneActivityFrom(snaps []worker.LaneSnapshot) []status.LaneActivity {
	if len(snaps) == 0 {
		return nil
	}
	out := make([]status.LaneActivity, len(snaps))
	for i, s := range snaps {
		out[i] = status.LaneActivity{
			Lane:         s.Lane,
			Queued:       s.Queued,
			Executing:    s.Executing,
			ExecCapacity: s.ExecCapacity,
			BusySince:    s.BusySince,
		}
	}
	return out
}

// maxCacheHeartbeatModelRows caps the per-dir model rows cacheReportFrom
// attaches to the heartbeat (citadel #682 P3, design doc §9.4) so a hoarder
// cache cannot balloon the heartbeat payload; CacheDirReport.EntryCount tells
// a consumer when this truncated a dir's rows.
const maxCacheHeartbeatModelRows = 32

// cacheReportFrom projects a cacheindex.Index snapshot onto the
// heartbeat-facing status.CacheReport (citadel #682 P3, design doc §9.4) --
// same reason swapStatsFrom/reservationsFrom/laneActivityFrom exist:
// internal/status keeps its heartbeat-facing types free of a dependency on
// internal/cacheindex's own types (a deliberate consistency choice, not an
// import-cycle necessity -- see status.CacheReport's doc comment), so this
// is the one place that translates it. Unlike those three, this is NOT a
// 1:1 field mirror -- CacheModelReport deliberately omits CacheDir (the
// parent grouping), Files (internal provenance), and Pinned (reserved,
// P5-only) -- so no TestCacheShapeParity-style reflection test is added
// here; the deliberate subset would fail one by design. Returns nil for a
// nil idx (defensive; Store.Snapshot() never actually returns nil).
func cacheReportFrom(idx *cacheindex.Index) *status.CacheReport {
	if idx == nil {
		return nil
	}
	meta := idx.Meta()
	byDir := idx.EntriesByDir()

	measuredByDir := map[string]int64{}
	familyByDir := map[string]string{}
	for _, d := range meta.Dirs {
		measuredByDir[d.Dir] = d.MeasuredBytes
		familyByDir[d.Dir] = d.Family
	}
	// A dir with a measured scan total but zero live entries (e.g. a
	// duplicate/orphan directory with nothing indexed) still gets a row --
	// union the dirs from both sources rather than iterating byDir alone.
	dirSet := map[string]bool{}
	for dir := range byDir {
		dirSet[dir] = true
	}
	for dir := range measuredByDir {
		dirSet[dir] = true
	}
	dirNames := make([]string, 0, len(dirSet))
	for dir := range dirSet {
		dirNames = append(dirNames, dir)
	}
	sort.Strings(dirNames)

	report := &status.CacheReport{ScannedAt: meta.ScannedAt}
	for _, dir := range dirNames {
		entries := byDir[dir]

		var indexed int64
		family := familyByDir[dir]
		for _, e := range entries {
			indexed += e.SizeBytes
			if family == "" {
				family = string(e.Family)
			}
		}
		report.TotalIndexedBytes += indexed

		dr := status.CacheDirReport{
			Dir:          dir,
			Family:       family,
			IndexedBytes: indexed,
			EntryCount:   len(entries),
		}
		if measured, ok := measuredByDir[dir]; ok {
			dr.MeasuredBytes = measured
			if measured > indexed {
				dr.UnindexedBytes = measured - indexed
			}
		}

		sort.SliceStable(entries, func(i, j int) bool { return entries[i].SizeBytes > entries[j].SizeBytes })
		rows := entries
		if len(rows) > maxCacheHeartbeatModelRows {
			rows = rows[:maxCacheHeartbeatModelRows]
		}
		for _, e := range rows {
			dr.Models = append(dr.Models, status.CacheModelReport{
				Model:     e.Model,
				Engine:    e.Engine,
				SizeBytes: e.SizeBytes,
				PulledAt:  e.PulledAt,
				LastUsed:  e.LastUsed,
				Source:    e.Source,
			})
		}
		report.Dirs = append(report.Dirs, dr)
	}

	if meta.LegacyHF != nil {
		report.LegacyHFCache = &status.LegacyCacheReport{
			Path:      meta.LegacyHF.Path,
			SizeBytes: meta.LegacyHF.SizeBytes,
		}
	}

	return report
}

// cacheGCReportFrom projects jobs.CacheGCStats onto the heartbeat-facing
// status.CacheGCReport (citadel #682 P5, design doc §10.4) -- same reason
// swapStatsFrom/reservationsFrom/laneActivityFrom/cacheReportFrom exist:
// internal/status cannot import internal/jobs. Returns nil when GC was
// never enabled/constructed for this process (stats.Enabled==false), which
// is what leaves CacheReport.Gc omitted.
func cacheGCReportFrom(stats jobs.CacheGCStats) *status.CacheGCReport {
	if !stats.Enabled {
		return nil
	}
	return &status.CacheGCReport{
		Enabled:               true,
		LastRunAt:             stats.LastRunAt,
		LastRunReclaimedBytes: stats.LastRunReclaimedBytes,
		TotalReclaimedBytes:   stats.TotalReclaimedBytes,
		LastSkipReason:        stats.LastSkipReason,
	}
}

// defaultWorkConsumerGroup is the consumer group both job sources consume as
// when --group is not given. The platform's job-result assignment keys on this
// shared name, so the worker identity/heartbeat must report the same group.
const defaultWorkConsumerGroup = "citadel-workers"

// resolveWorkConsumerGroup returns the consumer group passed to every job
// source and reported in the worker identity. Priority: explicit --group >
// shared default. It deliberately has no per-node fallback (issue #1591): the
// sources are built before a late resolution could run, so a per-node group
// would only make the reported group disagree with the one actually consumed.
func resolveWorkConsumerGroup(explicit string) string {
	if explicit != "" {
		return explicit
	}
	return defaultWorkConsumerGroup
}

// DeviceConfig holds device authentication configuration from the global config file.
type DeviceConfig struct {
	Role           config.WorkerRole `yaml:"role,omitempty"`
	DeviceAPIToken string            `yaml:"device_api_token"`
	APIBaseURL     string            `yaml:"api_base_url"`
	OrgID          string            `yaml:"org_id"`
	// OwnerUserID is the authenticated account owner's user ID, persisted
	// beside org_id from the device-auth response (citadel-cli#2030) and read
	// by SESSION_SEARCH as the local owner pin. A configuration written before
	// that remains readable; its empty pin refuses every remote session search.
	OwnerUserID string `yaml:"owner_user_id,omitempty"`
	OrgName     string `yaml:"org_name"`
	RedisURL    string `yaml:"redis_url"`
	UserEmail   string `yaml:"user_email"`
	UserName    string `yaml:"user_name"`
	// AceteamAPIKey is an optional user act_ API key for surfaces the
	// device token cannot reach (Team Chat, MCP). Set manually by the user;
	// device auth never writes it. See aceteam-ai/citadel-cli#495.
	AceteamAPIKey string `yaml:"aceteam_api_key"`
	// FabricNodeID is the numeric AceTeam fabric/platform node ID (aceteam
	// #8139), once a backend echo point has sent one. Empty on every node
	// today -- see docs/design-node-identity-receipts.md §2 and
	// cmd/whoami.go's NodeIdentity.PlatformNodeID, which reads this field.
	FabricNodeID string `yaml:"fabric_node_id"`
	// NexusURL is the nexus/control URL this node enrolled against
	// (citadel-cli#1110). Written by saveNexusURLToConfig at every enroll site;
	// read-side convenience here. The reconnect paths deliberately resolve it
	// via network.ResolveControlURL (which reads the same config.yaml directly),
	// NOT via this field, so an authkey-only node whose config has no device
	// token (getDeviceConfigFromFile returns nil) still reconnects to the right
	// control plane.
	NexusURL string `yaml:"nexus_url"`
	// BrowserSlots is the shared concurrent browser-session count for this node
	// (citadel-cli#1760). 0 keeps the default; CITADEL_COBROWSE_MAX_SESSIONS
	// still overrides it.
	BrowserSlots      int    `yaml:"browser_slots"`
	BrowserAppliance  bool   `yaml:"browser_appliance"`
	BrowserWindowSize string `yaml:"browser_window_size"`
}

// sessionSearchPinnedOwner reads the owner pin without mutating the device
// config. The handler refuses an empty or malformed value.
func sessionSearchPinnedOwner(dc *DeviceConfig) string {
	if dc == nil {
		return ""
	}
	return dc.OwnerUserID
}

// getDeviceConfigFromFile reads device authentication config from the
// device/org config file (config.yaml: device_api_token, org_id, org_name,
// user_email, user_name, redis_url, ...). This is the single read path for
// every `deviceConfig := getDeviceConfigFromFile()` call site in cmd/
// (login, work, whoami, controlcenter, notify, logs, deploy, reconnect,
// keyrenew, mcp, ...), so fixing it here converges all of them at once.
//
// It checks deviceConfigDirs() (cmd/devicecreds_hooks.go) in order:
// network.GetNodeConfigDir() (machine-convergent, matching
// saveDeviceConfigToFile's write location as of citadel-cli#845) first, then
// the legacy invoker-scoped platform.ConfigDir() as a read-only fallback for
// a node whose config was written before #845 and hasn't re-run citadel
// init/login/reauth since. See CLAUDE.md's ConfigDir()/GetNodeConfigDir()
// section. internal/worker reaches the SAME search order via
// config.LoadDeviceCredsConverged, wired to deviceConfigDirs through
// config.DeviceConfigDirsHook (internal/config is a leaf and cannot import
// internal/network directly -- see cmd/devicecreds_hooks.go).
//
// The actual search is the pure, directly-testable readDeviceConfigFromDirs --
// split out the same way network.GetStateDir/resolveStateDir are, since
// deviceConfigDirs()'s real entries depend on env/HOME/filesystem state a
// unit test should not have to fake end-to-end.
func getDeviceConfigFromFile() *DeviceConfig {
	return readDeviceConfigFromDirs(deviceConfigDirs())
}

// readDeviceConfigFromDirs searches dirs, in order, for a <dir>/config.yaml
// with a non-empty device_api_token or redis_url, and returns the first
// match. Pure aside from the file reads, so a test can pass fabricated
// directories instead of the real config.DeviceConfigDirs() -- e.g. to prove
// that a config written to what a root-context invocation resolves as
// network.GetNodeConfigDir() is read back correctly by a non-root-context
// invocation that resolves the SAME GetNodeConfigDir (even though their
// respective platform.ConfigDir() would diverge -- see CLAUDE.md's
// ConfigDir()/GetNodeConfigDir() section and citadel-cli#845).
//
// A missing file (os.IsNotExist) is the expected, silent case for every
// candidate that simply hasn't been written yet. Any OTHER read error --
// most notably EACCES, the concrete risk for the new preferred candidate: a
// `sudo citadel init --provision` writes network.GetNodeConfigDir()/config.yaml
// root-owned 0600 before the chown pass that normally follows network
// connection runs -- is logged at Debug rather than swallowed, so a
// mysteriously-empty read is traceable instead of silently falling back to
// (possibly stale) legacy data.
func readDeviceConfigFromDirs(dirs []string) *DeviceConfig {
	for _, dir := range dirs {
		globalConfigFile := filepath.Join(dir, "config.yaml")
		data, err := os.ReadFile(globalConfigFile)
		if err != nil {
			if !os.IsNotExist(err) {
				Debug("readDeviceConfigFromDirs: cannot read %s: %v", globalConfigFile, err)
			}
			continue
		}

		var dc DeviceConfig
		if err := yaml.Unmarshal(data, &dc); err != nil {
			continue
		}

		// Skip if no relevant config found in this candidate.
		if dc.DeviceAPIToken == "" && dc.RedisURL == "" {
			continue
		}

		return &dc
	}
	return nil
}

// createUsagePublishFn returns a function that publishes usage records to Redis.
// Returns nil if no publish target is available (records will be stored locally only).
func createUsagePublishFn(useAPI bool, apiSource *worker.APISource, redisURL, redisPass string) usage.PublishFunc {
	const streamName = "node:usage:stream"
	const maxLen int64 = 50000

	if useAPI && apiSource != nil {
		// API mode: use the secure API client
		return func(ctx context.Context, records []usage.UsageRecord) error {
			client := apiSource.Client()
			for _, r := range records {
				payload, err := json.Marshal(usageStreamEntry{
					Version: usage.PayloadVersion,
					NodeID:  r.NodeID,
					Record:  usageRecordPayload(r),
				})
				if err != nil {
					return fmt.Errorf("marshal usage record: %w", err)
				}
				if err := client.StreamAdd(ctx, streamName, map[string]string{
					"data": string(payload),
				}, maxLen); err != nil {
					return fmt.Errorf("stream add: %w", err)
				}
			}
			return nil
		}
	}

	if redisURL != "" {
		// Direct Redis mode: create client once, reuse across sync cycles
		opts, err := goredis.ParseURL(redisURL)
		if err != nil {
			return nil
		}
		if redisPass != "" {
			opts.Password = redisPass
		}
		rdb := goredis.NewClient(opts)

		return func(ctx context.Context, records []usage.UsageRecord) error {
			for _, r := range records {
				payload, err := json.Marshal(usageStreamEntry{
					Version: usage.PayloadVersion,
					NodeID:  r.NodeID,
					Record:  usageRecordPayload(r),
				})
				if err != nil {
					return fmt.Errorf("marshal usage record: %w", err)
				}
				if err := rdb.XAdd(ctx, &goredis.XAddArgs{
					Stream: streamName,
					MaxLen: maxLen,
					Approx: true,
					Values: map[string]string{
						"data": string(payload),
					},
				}).Err(); err != nil {
					return fmt.Errorf("xadd: %w", err)
				}
			}
			return nil
		}
	}

	return nil
}

type usageStreamEntry struct {
	Version string          `json:"version"`
	NodeID  string          `json:"nodeId"`
	Record  usageRecordJSON `json:"record"`
}

// usageRecordJSON is the JSON representation published to Redis. The payload is
// v4 (usage.PayloadVersion) for aceteam#11146 / citadel-cli#1291: on top of C7's
// work attribution (origin/orgId/workAction), typed units, the receipt manifest
// binding, and #1287's flow-attribution fields (flowRunId/flowNodeId/
// delegatedNodeId/nodeUid/receiptIds), it adds the signed work-receipt BODIES
// (receipts[] + receiptsTruncated) so central's verify_and_store_work_receipt()
// has the bytes to attest. Each receipts[] element is a v2 AEP receipt map
// EXACTLY as aep.AEPReceiptV2.ToMap() emits it (no wrapper). ErrorMessage is
// intentionally excluded to avoid leaking internal error details.
type usageRecordJSON struct {
	JobID                 string           `json:"jobId"`
	JobType               string           `json:"jobType"`
	Backend               string           `json:"backend,omitempty"`
	Model                 string           `json:"model,omitempty"`
	Status                string           `json:"status"`
	StartedAt             string           `json:"startedAt"`
	CompletedAt           string           `json:"completedAt"`
	DurationMs            int64            `json:"durationMs"`
	PromptTokens          int64            `json:"promptTokens,omitempty"`
	CompletionTokens      int64            `json:"completionTokens,omitempty"`
	TotalTokens           int64            `json:"totalTokens,omitempty"`
	RequestBytes          int64            `json:"requestBytes,omitempty"`
	ResponseBytes         int64            `json:"responseBytes,omitempty"`
	Origin                string           `json:"origin,omitempty"`
	OrgID                 string           `json:"orgId,omitempty"`
	WorkAction            string           `json:"workAction,omitempty"`
	Units                 map[string]int64 `json:"units,omitempty"`
	ReceiptManifestSHA256 string           `json:"receiptManifestSha256,omitempty"`
	ReceiptSigned         bool             `json:"receiptSigned,omitempty"`
	// Flow attribution (citadel-cli#1287), carried by the outbox so central
	// fabric_run_work can join node work to a flow run.
	FlowRunID       string   `json:"flowRunId,omitempty"`
	FlowNodeID      string   `json:"flowNodeId,omitempty"`
	DelegatedNodeID string   `json:"delegatedNodeId,omitempty"`
	NodeUID         string   `json:"nodeUid,omitempty"`
	ReceiptIDs      []string `json:"receiptIds,omitempty"`
	// Signed work-receipt bodies (aceteam#11146 / citadel-cli#1291). Receipts is
	// the array central's NodeUsageRecord.receipts (list[dict]) attests; each
	// element is a v2 receipt map verbatim from ToMap(). ReceiptsTruncated is the
	// count dropped to keep the record under the stream bound (0/absent when none).
	Receipts          []map[string]any `json:"receipts,omitempty"`
	ReceiptsTruncated int              `json:"receiptsTruncated,omitempty"`
	// Verified caller of a call served to a mesh peer: the peer's stable device
	// id and owner id from the coordination server's WhoIs. Additive; a consumer
	// that does not read them ignores them.
	CallerNodeID  string `json:"callerNodeId,omitempty"`
	CallerOwnerID string `json:"callerOwnerId,omitempty"`
}

func usageRecordPayload(r usage.UsageRecord) usageRecordJSON {
	return usageRecordJSON{
		JobID:                 r.JobID,
		JobType:               r.JobType,
		Backend:               r.Backend,
		Model:                 r.Model,
		Status:                r.Status,
		StartedAt:             r.StartedAt.UTC().Format(time.RFC3339),
		CompletedAt:           r.CompletedAt.UTC().Format(time.RFC3339),
		DurationMs:            r.DurationMs,
		PromptTokens:          r.PromptTokens,
		CompletionTokens:      r.CompletionTokens,
		TotalTokens:           r.TotalTokens,
		RequestBytes:          r.RequestBytes,
		ResponseBytes:         r.ResponseBytes,
		Origin:                r.Origin,
		OrgID:                 r.OrgID,
		WorkAction:            r.WorkAction,
		Units:                 r.Units,
		ReceiptManifestSHA256: r.ReceiptManifestSHA256,
		ReceiptSigned:         r.ReceiptSigned,
		FlowRunID:             r.FlowRunID,
		FlowNodeID:            r.FlowNodeID,
		DelegatedNodeID:       r.DelegatedNodeID,
		NodeUID:               r.NodeUID,
		ReceiptIDs:            r.ReceiptIDs,
		Receipts:              r.Receipts,
		ReceiptsTruncated:     r.ReceiptsTruncated,
		CallerNodeID:          r.CallerStableID,
		CallerOwnerID:         r.CallerOwnerID,
	}
}

// permissionsToHeartbeat converts config.Permissions to the heartbeat wire format.
func permissionsToHeartbeat(p *config.Permissions) *heartbeat.PermissionState {
	if p == nil {
		return nil
	}
	return &heartbeat.PermissionState{
		Browser:       p.Browser,
		ContainerHost: p.ContainerHost,
		ExpiresAt:     p.ExpiresAt,
		Console:       p.Console,
		Desktop:       p.Desktop,
		Files:         p.Files,
		Services:      p.Services,
		SSH:           p.SSH,
		Shell:         p.Shell,
		HasPasscode:   p.HasPasscode(),
	}
}

// currentPermissionsForHeartbeat re-reads permissions.yaml from disk and
// converts it to the heartbeat wire format. It is registered as a heartbeat
// permissions PROVIDER (heartbeat.RedisPublisher/APIPublisher's
// SetPermissionsProvider), called fresh on every ~30s heartbeat, rather than
// converted once at startup and cached — permissions.yaml (including the
// node passcode, citadel #758) can change out from under a running worker via
// `citadel passcode set`/`clear`, the Control Center, or APPLY_DEVICE_CONFIG,
// all of which are separate write paths from this one. A stale one-shot
// snapshot would silently reintroduce the exact staleness citadel #758 exists
// to remove. config.LoadPermissions is a small YAML file read (the same cost
// every passcode/permission enforcement path already pays per request), so
// re-reading every heartbeat is cheap.
func currentPermissionsForHeartbeat(applied *config.Permissions) *heartbeat.PermissionState {
	desired := loadNodePermissions()
	return permissionsToHeartbeatWithApplied(desired, applied)
}

// Explicit lifecycle ownership: imports/constructors/getters never probe. The
// loop is shared by heartbeat and job completion; OS uninterruptible reap is
// not an absolute wall-time guarantee.
func startClockMonitor(parent context.Context) (*clockstate.Monitor, func()) {
	monitor := clockstate.New()
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() { defer close(done); monitor.Run(ctx) }()
	return monitor, func() { cancel(); <-done }
}

func permissionsToHeartbeatWithApplied(desired, applied *config.Permissions) *heartbeat.PermissionState {
	state := permissionsToHeartbeat(desired)
	if state != nil && applied != nil {
		state.Applied = &heartbeat.AppliedPermissionState{
			Console:  applied.Console,
			Desktop:  applied.Desktop,
			Browser:  applied.Browser,
			Files:    applied.Files,
			Services: applied.Services,
			SSH:      applied.SSH,
			// SHELL_COMMAND reloads this permission for every job, so its
			// applied value advances with persisted intent without a restart.
			Shell: desired.Shell,
		}
	}
	return state
}

// ensureManagedTmux best-effort provisions a Citadel-managed tmux binary so the
// terminal server can back sessions with persistent tmux on nodes that lack a
// system tmux. It is intentionally non-fatal and quiet:
//   - if tmux is already resolvable (CITADEL_TMUX_BIN / PATH / managed), do
//     nothing;
//   - if the platform is gated/unsupported or the download/verify fails, log at
//     debug level and return — the terminal server already falls back to a bare,
//     non-persistent shell.
//
// Set CITADEL_TMUX_NO_INSTALL=1 (or true) to skip provisioning entirely.
func ensureManagedTmux() {
	if v := os.Getenv("CITADEL_TMUX_NO_INSTALL"); v == "1" || strings.EqualFold(v, "true") {
		Debug("managed tmux install disabled via CITADEL_TMUX_NO_INSTALL")
		return
	}
	if tmux.IsAvailable() {
		return
	}
	if !tmuxinstall.Available() {
		Debug("no managed tmux artifact for this platform; terminals use a bare shell")
		return
	}
	inst := tmuxinstall.New()
	if _, err := inst.Ensure(); err != nil {
		Debug("managed tmux install failed (falling back to bare shell): %v", err)
		return
	}
	Log("Installed Citadel-managed tmux at %s", inst.DestPath())
}

func init() {
	workCmd.Flags().StringVar(&workRole, "role", "", "Worker scheduling role: full (default) or control; overrides config.yaml until restart")
	rootCmd.AddCommand(workCmd)

	// Queue flags
	workCmd.Flags().StringVar(&workQueue, "queue", "", "Queue/stream name to consume from (default: jobs:v1:cpu-general)")
	workCmd.Flags().StringVar(&workGroup, "group", "", "Consumer group name (default: citadel-workers)")
	workCmd.Flags().IntVar(&workPollMs, "poll-ms", 5000, "Block timeout in milliseconds")
	workCmd.Flags().IntVar(&workMaxRetries, "max-retries", 3, "Maximum retry attempts before DLQ")

	// Debug flags (hidden) - direct Redis for development/debugging only
	workCmd.Flags().StringVar(&workRedisURL, "debug-redis-url", "", "Direct Redis URL for debugging (bypasses API mode)")
	workCmd.Flags().StringVar(&workRedisPass, "debug-redis-password", "", "Redis password for debugging")
	workCmd.Flags().MarkHidden("debug-redis-url")
	workCmd.Flags().MarkHidden("debug-redis-password")

	// Status flags
	workCmd.Flags().IntVar(&workStatusPort, "status-port", 0, "Enable status HTTP server on port (0 = disabled)")
	workCmd.Flags().BoolVar(&workStatusBindLAN, "status-bind-lan", false, "Serve the local status and control servers on ALL interfaces (default: loopback plus separate mesh listeners; or set CITADEL_STATUS_BIND_LAN=1)")
	workCmd.Flags().StringVar(&workBaseURL, "base-url", "", "AceTeam API base URL (default: https://aceteam.ai, or set ACETEAM_URL env)")
	workCmd.Flags().StringVar(&workAPIKey, "api-key", "", "API key for authentication (or set CITADEL_API_KEY env)")
	workCmd.Flags().StringVar(&workNodeName, "node-name", "", "Node name for status reporting (default: hostname)")

	// SSH key sync flags
	workCmd.Flags().BoolVar(&workSSHSync, "ssh-sync", false, "Enable SSH authorized_keys synchronization from AceTeam")
	workCmd.Flags().IntVar(&workSSHSyncMins, "ssh-sync-interval", 5, "SSH sync interval in minutes")

	// Redis status publishing flags
	workCmd.Flags().BoolVar(&workRedisStatus, "redis-status", true, "Enable Redis status publishing for real-time updates")
	workCmd.Flags().StringVar(&workDeviceCode, "device-code", "", "Device authorization code for config lookup (or set CITADEL_DEVICE_CODE env)")
	workCmd.Flags().StringVar(&workStatusChannel, "status-channel", "", "Override Redis pub/sub channel for status (default: node:status:{node-name})")

	// Terminal server flags
	workCmd.Flags().BoolVar(&workTerminal, "terminal", true, "Enable terminal WebSocket server (enabled by default; use --no-terminal to disable)")
	workCmd.Flags().BoolVar(&workNoTerminal, "no-terminal", false, "Disable the terminal WebSocket server")
	workCmd.Flags().StringVar(&workTerminalHost, "terminal-host", "", "Terminal server bind address (env: CITADEL_TERMINAL_HOST, default: 127.0.0.1)")
	workCmd.Flags().IntVar(&workTerminalPort, "terminal-port", 7860, "Terminal server port (default: 7860)")
	workCmd.Flags().BoolVar(&workTerminalDebug, "terminal-debug", false, "Enable verbose debug logging for terminal server")

	// Service auto-start flags
	workCmd.Flags().BoolVar(&workNoServices, "no-services", false, "Skip auto-starting services from manifest")
	workCmd.Flags().BoolVar(&workWaitServices, "wait-services", false, "Block until all manifest services are up before subscribing to job streams (default: start services asynchronously)")

	// Update check flags (deprecated - update check now runs on all commands via root.go)
	workCmd.Flags().BoolVar(&workNoUpdate, "no-update", false, "(Deprecated) No longer has any effect - use 'citadel update disable' instead")
	workCmd.Flags().BoolVar(&workNoFootprint, "no-footprint", false, "Disable the background resource-footprint sampler")
	workCmd.Flags().BoolVar(&workNoSingleInstance, "no-single-instance", false, "Allow a second worker to run for this node (skips the single-instance lock)")
	workCmd.Flags().BoolVar(&workAttach, "attach", false, "When a worker is already running, print its full status banner and exit 0 (default: banner on an interactive terminal, a concise no-op notice otherwise)")
	workCmd.Flags().BoolVar(&workNoAttach, "no-attach", false, "When a worker is already running, refuse with exit 1 instead of the exit-0 no-op notice/banner")
	workCmd.Flags().BoolVar(&workNoKeyRenew, "no-key-renew", false, "Disable the background Headscale node-key renewer (renews the key before expiry while online)")
	workCmd.Flags().MarkDeprecated("no-update", "use 'citadel update disable' to disable auto-update checks")

	// Auto-update (periodic self-update) flags
	workCmd.Flags().BoolVar(&workAutoUpdate, "auto-update", false, "Periodically check for and install newer releases (or set CITADEL_AUTO_UPDATE=true)")
	workCmd.Flags().StringVar(&workAutoUpdateInterval, "auto-update-interval", "", "Interval between auto-update checks, e.g. 1h, 30m (default 1h; or set CITADEL_AUTO_UPDATE_INTERVAL)")

	// Heartbeat stats (Fabric Pulse) flags. Collection is on by default; the
	// kill switch is CITADEL_HEARTBEAT_STATS=false.
	workCmd.Flags().StringVar(&workHeartbeatStatsInterval, "heartbeat-stats-interval", "", "Interval between GPU/inference stats collections for the heartbeat stats block, e.g. 10s, 30s (default 10s; or set CITADEL_HEARTBEAT_STATS_INTERVAL; disable stats with CITADEL_HEARTBEAT_STATS=false)")

	// Capability detection flags
	workCmd.Flags().StringVar(&workCapabilities, "capabilities", "", "Additional comma-separated capability tags (e.g., gpu:rtx4090,llm:llama3)")
	workCmd.Flags().BoolVar(&workAutoDetect, "auto-detect", false, "(Deprecated) Capabilities are now always auto-detected unless declared in citadel.yaml")

	// Concurrency flags
	workCmd.Flags().IntVar(&workMaxConcurrency, "max-concurrency", 0, "Maximum concurrent jobs (0 = auto-detect from GPU count)")

	// Workspace flags
	workCmd.Flags().StringVar(&workWorkspaceDir, "workspace", "", "Workspace directory for file-operation jobs (or set CITADEL_WORKSPACE env)")
	workCmd.Flags().BoolVar(&workAllowReadOutsideWorkspace, "allow-read-outside-workspace", false, "Allow read-only file ops to access paths outside the workspace sandbox (or set CITADEL_ALLOW_READ_OUTSIDE_WORKSPACE=true)")

	// Gateway flags
	workCmd.Flags().BoolVar(&workGateway, "gateway", true, "Start the HTTPS gateway in-process (enabled by default; use --no-gateway to disable)")
	workCmd.Flags().BoolVar(&workNoGateway, "no-gateway", false, "Disable the HTTPS gateway")
	workCmd.Flags().IntVar(&workGatewayPort, "gateway-port", 8443, "HTTPS gateway port (default: 8443)")
	workCmd.Flags().StringVar(&workGatewayBind, "gateway-bind", defaultGatewayBind, "Gateway bind host. Default is loopback; the mesh listener is always added. A non-loopback value is an explicit LAN opt-in and is logged loudly")
	workCmd.Flags().IntVar(&workGatewayVNC, "gateway-vnc-port", 6080, "VNC websockify port for gateway proxy")
	workCmd.Flags().IntVar(&workGatewayEmbedding, "gateway-embedding-port", 8102, "Local TEI embedding service port (/v1/embeddings upstream)")
	workCmd.Flags().BoolVar(&workGatewayNoTLS, "gateway-no-tls", false, "Disable TLS on the gateway (for testing only)")
	workCmd.Flags().StringVar(&workGatewayCertDir, "gateway-cert-dir", "", "Custom directory for gateway TLS certificates")
	workCmd.Flags().MarkHidden("gateway-no-tls")

	// Egress relay flag (citadel #787)
	workCmd.Flags().BoolVar(&workEgressRelay, "egress-relay", false, "Force-enable the on-node SOCKS5 egress relay regardless of persisted config/env (see 'citadel egress-relay')")
}

// initProvisionHandler creates a provision.Handler backed by the Docker
// backend with state persisted in the Citadel config directory.
// Returns nil if initialization fails (provisioning API will be unavailable).
func initProvisionHandler() *provision.Handler {
	configDir := platform.ConfigDir()
	store, err := provision.NewStore(configDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "   - provision store init failed: %v\n", err)
		return nil
	}
	docker, err := provision.NewDockerBackend()
	if err != nil {
		fmt.Fprintf(os.Stderr, "   - provision docker backend init failed: %v\n", err)
		return nil
	}
	backends := map[provision.ResourceType]provision.Backend{
		provision.ResourceTypeDocker: docker,
	}
	mgr := provision.NewManager(store, backends)
	// Reconcile persisted resources against actual Docker state on startup.
	// This detects containers that crashed or were removed while the daemon
	// was down and updates their status accordingly.
	mgr.ReconcileAll(context.Background())
	return provision.NewHandler(mgr)
}

// splitAndTrim splits a comma-separated env value into non-empty, trimmed items.
// Used for CITADEL_COORDINATOR_SANS (the allowlist of coordinator SAN URIs that
// may invoke mutating control endpoints -- issue #5028).
func splitAndTrim(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Keep telemetry outside the tsnet identity directory. Its presence must not
// make a cleared mesh identity look like saved network state. The path is
// owned by network.MemoryCgroupsStateDir so every caller derives it the
// same way.
func workerMemoryCgroupStateDir() string {
	return network.MemoryCgroupsStateDir()
}
