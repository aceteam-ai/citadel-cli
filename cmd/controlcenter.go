// cmd/controlcenter.go
package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cacheindex"
	"github.com/aceteam-ai/citadel-cli/internal/capabilities"
	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/clilog"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/demo"
	"github.com/aceteam-ai/citadel-cli/internal/deskstream"
	"github.com/aceteam-ai/citadel-cli/internal/desktop"
	"github.com/aceteam-ai/citadel-cli/internal/heartbeat"
	"github.com/aceteam-ai/citadel-cli/internal/instance"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/laneop"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
	"github.com/aceteam-ai/citadel-cli/internal/nodestate"
	"github.com/aceteam-ai/citadel-cli/internal/pairingdisplay"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	pmx "github.com/aceteam-ai/citadel-cli/internal/proxmox"
	"github.com/aceteam-ai/citadel-cli/internal/pulse"
	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/teamchat"
	"github.com/aceteam-ai/citadel-cli/internal/telemetry"
	"github.com/aceteam-ai/citadel-cli/internal/terminal"
	"github.com/aceteam-ai/citadel-cli/internal/tui"
	"github.com/aceteam-ai/citadel-cli/internal/tui/controlcenter"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/aceteam-ai/citadel-cli/internal/usage"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
	"github.com/aceteam-ai/citadel-cli/internal/workflow"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
	"github.com/aceteam-ai/citadel-cli/services"
	"github.com/google/uuid"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/mem"
	"github.com/spf13/cobra"
)

// Worker state for TUI management
var (
	ccWorkerMu      sync.Mutex
	ccWorkerRunning bool
	// ccWorkerConsuming is true only while runTUIWorker is actually THIS
	// process's job consumer for the node -- i.e. it passed the workerHeld
	// check and reached its own consume loop, rather than falling into
	// monitor-only mode beside a dedicated `citadel work`. It backs
	// controlcenter.WorkerCallbacks.OwnsConsumption, the signal the
	// detach-on-quit modal (issue #658) uses to decide whether quitting this
	// TUI would actually stop job processing for the node.
	ccWorkerConsuming bool
	ccWorkerCancel    context.CancelFunc
	ccWorkerQueue     string
	ccActivityFn      func(level, msg string)
	ccHeartbeatFn     func(active bool) // Callback when heartbeat publishes
)

// Demo server state
var (
	ccDemoServer *demo.Server
	ccDemoCancel context.CancelFunc
	ccDemoPort   = 7777
)

// Terminal server state.
//
// ccTerminalServer and ccTerminalRunning are accessed concurrently by the VPN
// listener supervisor (ccSuperviseVPNListeners and the attach* helpers it
// calls) and the start/stop paths, so they are atomics. They must NOT be
// guarded by ccVPNMu: startTerminalServer sets the running flag and then calls
// attachTerminalVPNListener, which locks ccVPNMu — a plain mutex around the
// flag would re-enter and deadlock (issue #319). ccTerminalOrgID/APIToken are
// only touched on the start/stop paths (never by the supervisor) so they stay
// plain.
var (
	ccTerminalServer   atomic.Pointer[terminal.Server]
	ccTerminalAuth     *terminal.CachingTokenValidator
	ccTerminalPort     = 7860
	ccTerminalRunning  atomic.Bool
	ccTerminalOrgID    string // orgID the terminal server was started with
	ccTerminalAPIToken string // device API token the terminal server was started with
)

// VNC server state. ccVNCServer/ccVNCRunning are atomics for the same reason as
// the terminal globals above (concurrent supervisor access; ccVPNMu must not
// guard them or attachVNCVPNListener would re-enter it). See issue #319.
var (
	ccVNCServer  atomic.Pointer[desktop.VNCServer]
	ccVNCPort    = 5900
	ccVNCRunning atomic.Bool
)

// H.264 desktop stream server state (citadel-cli#338). Mirrors the VNC state
// above: atomics for concurrent supervisor access, exposed over the tsnet mesh
// via attachH264VPNListener. Gated on the same desktop permission as VNC.
var (
	ccH264Server  atomic.Pointer[deskstream.Server]
	ccH264Port    = deskstream.DefaultPort
	ccH264Running atomic.Bool
)

// vpnListener wraps a tsnet VPN listener with a liveness flag. tsnet does not
// expose an explicit "listener torn down on reconnect" event, so we detect
// death the only reliable way available: when the server's accept loop calls
// Accept() and it returns a non-recoverable error (the listener was closed by
// the tsnet teardown). The flag is set from inside Accept, so it works
// regardless of whether the tailnet IP changed — covering the issue #317
// same-IP blip where the node returns to the *same* address with a dead
// listener (machine key preserved → same IP). See issue #317.
type vpnListener struct {
	net.Listener
	dead   atomic.Bool
	closed atomic.Bool // set when we deliberately Close() it (re-attach/shutdown)
}

func (l *vpnListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil && !l.closed.Load() && errors.Is(err, net.ErrClosed) {
		// Only a closed/torn-down listener is terminal — mark it dead so the
		// supervisor re-attaches it. This mirrors the server accept loops, which
		// treat only net.ErrClosed as terminal and continue on transient errors
		// (issue #319): a transient Accept error must NOT trigger a needless
		// tear-down/rebind. (When we close it on purpose, closed is already set.)
		l.dead.Store(true)
	}
	return conn, err
}

func (l *vpnListener) Close() error {
	l.closed.Store(true)
	return l.Listener.Close()
}

func (l *vpnListener) isDead() bool { return l.dead.Load() }

// VPN-listener attachment state (issue #317).
//
// The VPN listener lifecycle is deliberately tracked separately from the
// server "running" flags above. A tsnet drop+recover tears down the listener
// bound to the tailnet IP while the localhost server keeps running, so the
// supervisor must be able to (re)attach a VPN listener even when the server
// object is already running. ccVPNMu guards all of the fields below and
// serializes attach attempts so the supervisor and the startup/login paths
// never race.
var (
	ccVPNMu              sync.Mutex
	ccDesktopLifecycleMu sync.Mutex

	ccVNCVPNListener *vpnListener // nil when no VNC VPN listener is attached
	ccVNCVPNIP       string       // tailnet IP the current VNC VPN listener is bound to

	ccH264VPNListener *vpnListener // nil when no H.264 VPN listener is attached
	ccH264VPNIP       string       // tailnet IP the current H.264 VPN listener is bound to

	ccTerminalVPNListener *vpnListener // nil when no terminal VPN listener is attached
	ccTerminalVPNIP       string       // tailnet IP the current terminal VPN listener is bound to
)

// listenVPNFn / isConnectedFn / currentVPNIPFn are indirection points for the
// network layer so the VPN-listener supervisor can be unit-tested without a
// live tailnet. Production wiring uses the real network package functions.
var (
	listenVPNFn        = network.ListenVPN
	isConnectedFn      = network.IsGlobalConnected
	currentVPNIPFn     = network.GetGlobalIPv4
	ccDesktopAllowedFn = nodeDesktopAllowed
)

// revokeDesktopVPNListeners closes both direct desktop listeners on a live
// permission loss. The local servers stay up so a later grant can reattach.
func revokeDesktopVPNListeners() {
	ccVPNMu.Lock()
	defer ccVPNMu.Unlock()
	revokeDesktopVPNListenersLocked()
}

func stopDesktopServersForPermissionLoss() {
	stopH264Server()
	stopVNCServer()
	revokeDesktopVPNListeners()
}

func revokeDesktopVPNListenersLocked() {
	if ccVNCVPNListener != nil {
		_ = ccVNCVPNListener.Close()
		if srv := ccVNCServer.Load(); srv != nil {
			srv.RemoveListener(ccVNCVPNListener)
		}
		ccVNCVPNListener = nil
		ccVNCVPNIP = ""
	}
	if ccH264VPNListener != nil {
		_ = ccH264VPNListener.Close()
		if srv := ccH264Server.Load(); srv != nil {
			srv.RemoveListener(ccH264VPNListener)
		}
		ccH264VPNListener = nil
		ccH264VPNIP = ""
	}
	platform.ClearEmbeddedVNCPort()
}

// controlCenterAPIPublisherConfig builds the heartbeat.APIPublisherConfig the
// control center uses when IT is this node's heartbeat publisher (workerHeld
// == false in the caller). Extracted to a pure, unit-testable function
// (TestControlCenterAPIPublisherConfigSetsMarkerDir) so the MarkerDir wiring
// below cannot silently regress: before citadel#429, this call site omitted
// MarkerDir entirely, so the control center never wrote the cross-process
// heartbeat marker (internal/heartbeat/marker.go) -- both `citadel status`
// and the TUI's own Backend: row would read "unknown" forever whenever the
// control center, rather than a dedicated `citadel work`, was the node's
// heartbeat publisher. Matches cmd/work.go's runWork wiring, which passes
// the same network.GetNodeConfigDir() (the machine-convergent node config
// dir -- see internal/heartbeat/marker.go's doc comment for why that, and
// not platform.ConfigDir(), is required here).
func controlCenterAPIPublisherConfig(client *redisapi.Client, nodeID, headscaleNodeID, orgID string, logFn func(level, msg string)) heartbeat.APIPublisherConfig {
	return heartbeat.APIPublisherConfig{
		Client:          client,
		NodeID:          nodeID,
		HeadscaleNodeID: headscaleNodeID,
		OrgID:           orgID,
		DebugFunc:       nil,
		LogFn:           logFn, // Route logs through TUI
		MarkerDir:       network.GetNodeConfigDir(),
	}
}

// gpuComputeCapsFn is the compute-capability probe behind the service choices
// and the start admission; a var so tests need no GPU.
var gpuComputeCapsFn = platform.GPUComputeCapsCached

// Keep a live, adoptable external engine visible without advertising a new
// managed CUDA launch. An isolated node never observes the shared endpoint.
func controlCenterAvailableServicesForHost(goos string, gpuCount func() int, serving func(context.Context, string, int) ([]string, bool)) []string {
	count := -1
	if goos == "linux" && gpuCount != nil {
		count = gpuCount()
	}
	var observed []string
	if goos == "linux" && count == 0 && composeProjectOverride() == "" && serving != nil {
		if port, ok := status.AdoptableExternalEnginePort("vllm"); ok {
			if _, live := serving(context.Background(), "vllm", port); live {
				observed = append(observed, "vllm")
			}
		}
	}
	return services.FilterByComputeCap(
		services.AvailableServicesForHost(goos, func() int { return count }, observed...), gpuComputeCapsFn)
}

func externalEngineServingForChoices(_ context.Context, name string, _ int) ([]string, bool) {
	_, live := adoptExternalEngineForStart(name)
	return nil, live
}

// runControlCenter launches the unified control center TUI
func runControlCenter() {
	if !tui.IsTTY() {
		fmt.Fprintln(os.Stderr, "Control center requires a terminal. Run 'citadel work' for headless/background operation.")
		os.Exit(1)
	}

	// Single-instance detection: a control-center TUI is already running (it holds
	// citadel.sock) in another terminal. Two terminals cannot share one bubbletea
	// TUI, so name the running instance and exit cleanly rather than silently
	// dropping the user into a surprise shell on the node (the reported confusion:
	// "this should've reattached to the TUI but went to a console"). An explicit
	// shell into the node remains available via `citadel attach --shell`.
	configDir := platform.ConfigDir()
	if instance.IsRunning(configDir) {
		if pid := instance.PID(configDir); pid > 0 {
			fmt.Fprintf(os.Stderr, "Citadel control center is already running (PID %d) in another terminal.\n", pid)
		} else {
			fmt.Fprintln(os.Stderr, "Citadel control center is already running in another terminal.")
		}
		fmt.Fprintln(os.Stderr, "Switch to that terminal to use it, or run `citadel attach --shell` for a shell on this node.")
		return
	}

	// Suppress tsnet/tailscale logs to prevent TUI corruption
	network.SuppressLogs()

	// Start the instance server for attach support
	instanceServer, _ := instance.Listen(configDir)
	if instanceServer != nil {
		_ = instance.WritePID(configDir)
	}

	// Start the demo server in the background
	startDemoServer()

	// The Control Center's activity log does not exist until New returns, so
	// the live permission apply below reaches it through this variable.
	var ccActivity func(level, msg string)
	cfg := controlcenter.Config{
		Version:          Version,
		AuthServiceURL:   authServiceURL,
		NexusURL:         nexusURL,
		RefreshFn:        gatherControlCenterData,
		StartServiceFn:   ccStartService,
		StopServiceFn:    ccStopService,
		RestartServiceFn: ccRestartService,
		AddServiceFn:     ccAddService,
		GetServicesFn: func() []string {
			return controlCenterAvailableServicesForHost(runtime.GOOS, platform.NvidiaGPUCountForCompose, externalEngineServingForChoices)
		},
		GetConfiguredFn:    ccGetConfiguredServices,
		GetServiceDetailFn: ccGetServiceDetail,
		GetServiceLogsFn:   ccGetServiceLogs,
		DeviceAuth: controlcenter.DeviceAuthCallbacks{
			StartFlow:  ccStartDeviceAuthFlow,
			PollToken:  ccPollDeviceAuthToken,
			Connect:    ccConnectWithDeviceToken,
			EndFlow:    ccEndDeviceAuthFlow,
			Disconnect: ccDisconnect,
		},
		Worker: controlcenter.WorkerCallbacks{
			Start:           ccStartWorker,
			Stop:            ccStopWorker,
			IsRunning:       ccWorkerIsRunning,
			OwnsConsumption: ccWorkerOwnsConsumption,
		},
		Permissions: controlcenter.PermissionsCallbacks{
			Load: func() *config.Permissions {
				return loadNodePermissions()
			},
			Save: func(p *config.Permissions) error {
				return saveNodePermissions(p)
			},
			SavePasscode: func(hash string) (*config.Permissions, error) {
				return updateNodePasscodeHash(nodePermissionsDir(), hash)
			},
			SaveToggle: func(name string, enabled bool) error {
				return toggleNodePermission(nodePermissionsDir(), name, enabled)
			},
			// Console and Desktop start or stop their listeners in this
			// process instead of waiting for a restart (citadel-cli#1502).
			Apply: func(name string, enabled bool) (string, error) {
				return ccApplyPermissionToggle(liveCCSurfaceOps(ccActivity), name, enabled)
			},
		},
		Sharing: controlcenter.SharingCallbacks{
			Load: func(ctx context.Context) (*controlcenter.SharingInfo, error) {
				svc, err := sharingService(ctx)
				if err != nil {
					return nil, err
				}
				sharing, err := svc.List(ctx)
				if err != nil {
					return nil, err
				}
				return sharingInfoForUI(sharing), nil
			},
			Add: func(ctx context.Context, orgID string) (*controlcenter.SharingInfo, error) {
				svc, err := sharingService(ctx)
				if err != nil {
					return nil, err
				}
				sharing, err := svc.Add(ctx, orgID)
				if err != nil {
					return nil, err
				}
				return sharingInfoForUI(sharing), nil
			},
			Remove: func(ctx context.Context, orgID string) (*controlcenter.SharingInfo, error) {
				svc, err := sharingService(ctx)
				if err != nil {
					return nil, err
				}
				sharing, err := svc.Remove(ctx, orgID)
				if err != nil {
					return nil, err
				}
				return sharingInfoForUI(sharing), nil
			},
		},
		OnConnect:       ccOnNetworkConnect,
		ConnectToPeerFn: ccConnectToPeer,
		// Chat is seeded with the snapshot resolvable at startup, but a node that
		// completes device authorization in-TUI persists its credentials only
		// afterward. ChatConfigProvider lets the ChatPage re-resolve them lazily
		// at connect() time — the same way the terminal/desktop/worker paths
		// resolve token+org at network-connect time — so a freshly-authed node no
		// longer shows a permanent "device authorization required" status.
		Chat:               buildChatConfig(),
		ChatConfigProvider: buildChatConfig,

		TeamChat:               buildTeamChatConfig(),
		TeamChatConfigProvider: buildTeamChatConfig,
		Proxmox:                buildProxmoxConfig(),
		Settings: controlcenter.SettingsCallbacks{
			LoadTelemetry: func() *config.Telemetry {
				return config.LoadTelemetry(platform.ConfigDir())
			},
			SaveTelemetry: func(t *config.Telemetry) error {
				return config.SaveTelemetry(platform.ConfigDir(), t)
			},
			LoadKeepAwake: func() *config.KeepAwake {
				return config.LoadKeepAwake(platform.ConfigDir())
			},
			SaveKeepAwake: func(k *config.KeepAwake) error {
				return config.SaveKeepAwake(platform.ConfigDir(), k)
			},
			LoadMouse: func() *config.Mouse {
				return config.LoadMouse(platform.ConfigDir())
			},
			SaveMouse: func(m *config.Mouse) error {
				return config.SaveMouse(platform.ConfigDir(), m)
			},
			// SetMouseEnabled is injected by the control center itself in Run(),
			// where the running tview app exists to receive EnableMouse.
			LoadRendering: func() *config.Rendering {
				return config.LoadRendering(platform.ConfigDir())
			},
			SaveRendering: func(r *config.Rendering) error {
				return config.SaveRendering(platform.ConfigDir(), r)
			},
			LoadMeeting: func() *config.Meeting {
				return config.LoadMeeting(platform.ConfigDir())
			},
			SaveMeeting: func(m *config.Meeting) error {
				return config.SaveMeeting(platform.ConfigDir(), m)
			},
			// Egress relay deliberately reads/writes network.GetNodeConfigDir(),
			// NOT platform.ConfigDir() like every other Settings callback above:
			// the CLI (`citadel egress-relay`), the local MCP tools, and
			// APPLY_DEVICE_CONFIG all persist to network.GetNodeConfigDir(), and
			// this page must converge on that same value or the four surfaces
			// disagree (citadel #787/#980/#979).
			LoadEgressRelay: func() *config.EgressRelay {
				return config.LoadEgressRelay(network.GetNodeConfigDir())
			},
			SaveEgressRelay: func(e *config.EgressRelay) error {
				return config.SaveEgressRelay(network.GetNodeConfigDir(), e)
			},
			// SetFullscreenEnabled is intentionally left nil: tview cannot swap the
			// terminal's alternate-screen mode on a running app. Today the toggle only
			// persists the preference; wiring a launch-time consumer that reads it at
			// screen creation lives in the control center's Run() path and is a
			// follow-up.
		},
		// Resolve the initial mouse state: persisted preference with the
		// --no-mouse flag applied as a session override.
		MouseEnabled: controlcenter.ResolveMouseEnabled(noMouse, config.LoadMouse(platform.ConfigDir()).Enabled),
		// Resolve the initial fullscreen-rendering state from the persisted
		// preference (defaults on). Consumed once at launch in Run(); a
		// mid-session toggle only applies on the next start.
		FullscreenEnabled: config.LoadRendering(platform.ConfigDir()).Fullscreen,
		WhatsApp:          buildWhatsAppCallbacks(),
		ModuleInstall:     buildModuleInstallCallbacks(),
	}

	cc := controlcenter.New(cfg)
	ccActivity = cc.AddActivity
	// tview owns the terminal; a device-link warning written to stderr would
	// garble the screen, so route it to the activity log instead.
	deviceLinkWarnFn = func(msg string) {
		cc.AddActivity("warning", strings.TrimSpace(strings.TrimPrefix(msg, "⚠️")))
	}

	// Show deferred update notification in TUI activity log (if any)
	if deferredUpdateNotification != "" {
		cc.AddActivity("info", fmt.Sprintf("Update available: %s -> %s (run '%s')", Version, deferredUpdateNotification, update.ManualUpdateCommandFor(update.CurrentBinaryIsHomebrewManaged())))
	}

	// Set heartbeat callback so worker can update TUI
	ccHeartbeatFn = cc.UpdateHeartbeat

	// Supervise the VNC + terminal VPN listeners for the lifetime of the TUI so
	// they self-heal across tsnet reconnects without relaunching citadel (issue
	// #317). Runs independently of the one-shot auto-connect goroutine below,
	// which only fires at startup/login.
	supervisorCtx, supervisorCancel := context.WithCancel(context.Background())
	defer supervisorCancel()
	go ccSuperviseVPNListeners(supervisorCtx, cc.AddActivity)

	// Handle OS signals (SIGINT/SIGTERM) so the TUI exits cleanly even when
	// Ctrl+C is delivered as a signal rather than a tcell key event, or when
	// the process is sent SIGTERM by a service manager. cc.Stop() is guarded by
	// sync.Once and stops the tview event loop first, so calling it from this
	// goroutine unblocks cc.Run() and triggers the teardown path below. Without
	// this, a real SIGINT had no handler at all and the process hung forever
	// (issue #312).
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigs
		cc.Stop()
	}()

	// Auto-connect to network and start worker
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		networkConnected := false

		// Try to reconnect if we have saved state
		if network.HasState() {
			cc.AddActivity("info", "Reconnecting to network...")
			connected, err := network.VerifyOrReconnect(ctx)
			if err != nil && errors.Is(err, network.ErrStaleState) {
				// Stale VPN keys — try auto-recovery with device API token
				deviceConfig := getDeviceConfigFromFile()
				if deviceConfig != nil && deviceConfig.DeviceAPIToken != "" {
					cc.AddActivity("info", "VPN keys expired, attempting auto-recovery...")
					apiBaseURL := deviceConfig.APIBaseURL
					if apiBaseURL == "" {
						apiBaseURL = authServiceURL
					}
					// Route through the single shared recovery policy
					// (cmd/reconnect.go) with churn disabled: this unattended TUI
					// path must never re-register the node under a new identity
					// (issue #1235). On a stale key it reattaches with the
					// preserved machine key or refuses, never ClearState().
					hostname := getWorkHostname()
					if result := recoverStaleVPN(ctx, deviceConfig, hostname, apiBaseURL, false); result.Connected {
						cc.AddActivity("success", "VPN reconnected")
						networkConnected = true
					} else {
						cc.AddActivity("warning", fmt.Sprintf("VPN recovery failed: %v", result.Err))
					}
				} else {
					cc.AddActivity("warning", "VPN keys expired, login required")
				}
			} else if err != nil {
				cc.AddActivity("warning", fmt.Sprintf("Network reconnect failed: %v", err))
			} else if connected {
				cc.AddActivity("success", "Connected to AceTeam Network")
				networkConnected = true
			}
		}

		// One startup display observation after the live mesh check, never
		// from refresh, heartbeat or automatic reconnect retry loops.
		if detail := observeDeviceLinkDiagnostic(ctx, getDeviceConfigFromFile(), defaultDeviceLinkObservation()); detail != "" {
			cc.AddActivity("warning", "Device link: "+detail)
		}

		// Gather initial data after network check
		if data, err := gatherControlCenterData(); err == nil {
			cc.UpdateData(data)
			networkConnected = data.Connected
		}

		// Set device URL for "V" key shortcut if connected
		if networkConnected {
			deviceURL := authServiceURL + "/fabric"
			if d, err := gatherControlCenterData(); err == nil && d.HeadscaleNodeID != "" {
				deviceURL = authServiceURL + "/fabric/machines/" + d.HeadscaleNodeID
			}
			cc.SetDeviceURL(deviceURL)
		}

		// Auto-start servers and worker after network is connected
		if networkConnected {
			ccOnNetworkConnect(cc.AddActivity)
			cc.ShowChat()
		} else {
			// Not connected - show login prompt after a short delay
			// to allow the TUI to fully initialize
			time.Sleep(1 * time.Second)
			cc.QueueShowLoginPrompt()
		}
	}()

	runErr := cc.Run()

	// Detach (issue #658): the user chose to leave the node's worker (and any
	// terminal/VNC/etc. servers this session started) running rather than
	// stopping them on quit. Only the TUI-owned subsystems are torn down here
	// (through the same bounded watchdog every other teardown step uses);
	// handleDetach keeps this process alive until it's told to stop, at which
	// point it runs the same node-service teardown the plain-quit path below
	// runs immediately.
	nodeSteps := nodeServiceShutdownSteps(instanceServer, configDir)

	if cc.DetachRequested() {
		gracefulShutdown([]shutdownStep{{name: "tui-cleanup", fn: cc.Cleanup}})
		handleDetach(nodeSteps)
		return
	}

	// Tear down all long-lived subsystems once the TUI event loop has exited.
	// Each step is bounded internally, but we run them through gracefulShutdown
	// so that a regression in any one teardown can never hang the process: after
	// a short grace period the watchdog force-exits, logging what was still
	// pending (issue #312). The background worker started by ccOnNetworkConnect
	// uses its own context.Background()-derived context and is NOT tied to the
	// TUI, so it must be cancelled explicitly here or its goroutines (Redis API
	// poll, heartbeat) would leak past exit.
	gracefulShutdown(append(
		[]shutdownStep{{name: "tui-cleanup", fn: cc.Cleanup}},
		nodeSteps...,
	))

	if runErr != nil {
		fmt.Fprintf(os.Stderr, "Control center error: %v\n", runErr)
		os.Exit(1)
	}
}

// nodeServiceShutdownSteps returns the teardown steps for every long-lived
// node-facing subsystem the control center may have started: the worker,
// the terminal/VNC/H.264/demo servers, and the instance server. It excludes
// the TUI-only "tui-cleanup" step (console/chat page teardown) deliberately
// -- callers add that separately, since the detach path (handleDetach, issue
// #658) runs it immediately on quit but defers everything in this slice
// until the detached process is actually told to stop.
func nodeServiceShutdownSteps(instanceServer *instance.Server, configDir string) []shutdownStep {
	return []shutdownStep{
		{name: "worker", fn: func() { _ = ccStopWorker() }},
		{name: "terminal-server", fn: stopTerminalServer},
		{name: "vnc-server", fn: stopVNCServer},
		{name: "h264-server", fn: stopH264Server},
		{name: "demo-server", fn: stopDemoServer},
		{name: "instance-server", fn: func() {
			if instanceServer != nil {
				instanceServer.Close()
				instance.RemovePID(configDir)
			}
		}},
	}
}

// handleDetach implements the bounded, honest form of "detach" chosen for
// issue #658: this OS process is kept alive instead of tearing down the
// worker/terminal/VNC/etc. subsystems it started, so the node keeps working
// exactly as it was while the Control Center was open. This is deliberately
// NOT full daemonization -- it does not fork/re-exec into a separate,
// independently-supervised process the way a real background service would
// (that is real, non-trivial additional plumbing; see the PR for issue #658
// for the tradeoff). The node therefore keeps working only as long as THIS
// process does; the message below points at `citadel service install`
// (internal/service -- systemd on Linux, launchd on macOS, a Windows Service
// on Windows, all behind the same Manager interface) as the correct way to
// keep it running unattended, rather than any shell-specific backgrounding
// trick that would only apply on some platforms.
func handleDetach(nodeSteps []shutdownStep) {
	fmt.Println()
	fmt.Println("Detached: the Control Center display has closed. This node's worker")
	fmt.Println("(and any terminal/VNC servers this session started) keep running in")
	fmt.Printf("this process (PID %d).\n", os.Getpid())
	fmt.Println()
	fmt.Println("This is NOT a background service -- the node keeps working only as")
	fmt.Println("long as this process does. To keep it running unattended, install")
	fmt.Println("Citadel as a background service:")
	fmt.Println()
	fmt.Println("    citadel service install")
	fmt.Println()
	fmt.Println("Press Ctrl+C in this window to stop the node.")

	detachSigs := make(chan os.Signal, 1)
	signal.Notify(detachSigs, syscall.SIGINT, syscall.SIGTERM)
	<-detachSigs

	gracefulShutdown(nodeSteps)
	os.Exit(0)
}

// startDemoServer starts the demo HTTP server in the background
func startDemoServer() {
	// Create info callback for demo server
	getInfo := func() demo.NodeInfo {
		hostname, _ := os.Hostname()
		info := demo.NodeInfo{
			Hostname: hostname,
			Version:  Version,
		}

		// Check network connection
		if network.IsGlobalConnected() {
			info.Connected = true
			if ip, err := network.GetGlobalIPv4(); err == nil {
				info.NetworkIP = ip
			}
		}

		// Get services from manifest
		if manifest, _, err := findAndReadManifest(); err == nil {
			for _, svc := range manifest.Services {
				info.Services = append(info.Services, svc.Name)
			}
		}

		return info
	}

	ccDemoServer = demo.NewServer(ccDemoPort, Version, getInfo)

	// Start in background with cancellable context
	var ctx context.Context
	ctx, ccDemoCancel = context.WithCancel(context.Background())
	go func() {
		// Ignore error - server runs until cancelled
		_ = ccDemoServer.Start(ctx)
	}()
}

// stopDemoServer stops the demo HTTP server
func stopDemoServer() {
	if ccDemoCancel != nil {
		ccDemoCancel()
	}
	if ccDemoServer != nil {
		_ = ccDemoServer.Stop()
	}
}

// ccConnectToPeer opens an interactive shell on the given peer IP, wired into
// the Control Center's Network Peers modal (issue #761, Enter=connect) via
// controlcenter.Config.ConnectToPeerFn. Reuses the exact same bare-target
// routing `citadel connect <peer>` uses (#754/PR #756): the ts-net terminal
// endpoint first (with an interactive node-passcode prompt on the gate), and
// the legacy raw-sshd path only when the terminal endpoint itself is
// unreachable. A throwaway *cobra.Command carries no --user/--port/--raw/
// --mesh flags, so connectToNode always takes the default (ts-net-first,
// fallback-on-unreachable) route here, the same default a bare `citadel
// connect <peer>` gets from the CLI.
func ccConnectToPeer(ip string) error {
	return connectToNode(&cobra.Command{}, ip)
}

// ccOnNetworkConnect starts terminal server, VNC server, and worker after VPN connects.
// Called both on auto-reconnect at startup and after interactive login.
func ccOnNetworkConnect(activityFn func(level, msg string)) {
	ccStartPermittedSurfaces(activityFn)

	deviceConfig := getDeviceConfigFromFile()
	if deviceConfig != nil && deviceConfig.DeviceAPIToken != "" {
		time.Sleep(500 * time.Millisecond)
		activityFn("info", "Starting worker...")
		if err := ccStartWorker(activityFn); err != nil {
			activityFn("warning", fmt.Sprintf("Worker auto-start failed: %v", err))
		}
	}
}

// ccStartPermittedSurfaces starts the terminal, VNC and H.264 listeners the
// saved permissions allow. It holds ccSurfaceMu so a live Built-in Services
// toggle cannot start or stop the same listener concurrently.
func ccStartPermittedSurfaces(activityFn func(level, msg string)) {
	ccSurfaceMu.Lock()
	defer ccSurfaceMu.Unlock()

	if orgID := getOrgIDFromConfig(); orgID != "" {
		// Detect if credentials changed (e.g., after re-pairing). If the terminal
		// server is already running with stale credentials, restart it so the
		// CachingTokenValidator fetches fresh token hashes from the platform API.
		currentAPIToken := ""
		if cfg := getDeviceConfigFromFile(); cfg != nil {
			currentAPIToken = cfg.DeviceAPIToken
		}
		if ccTerminalRunning.Load() && (orgID != ccTerminalOrgID || currentAPIToken != ccTerminalAPIToken) {
			activityFn("info", "Credentials changed, restarting terminal server...")
			stopTerminalServer()
		}

		// Console permission gate (aceteam#6524): the control-center node stands up
		// its own terminal server with a VPN listener, so — exactly like `citadel
		// work` — starting it must be gated on the operator opting `console` in, not
		// just on being connected. A fresh node has `console` default-DENY, so no
		// terminal listener goes on the org mesh. When enabled, the passcode
		// verifier wired in startTerminalServer gates every connection.
		if loadNodePermissions().Console {
			if err := startTerminalServer(orgID, activityFn); err != nil {
				activityFn("warning", fmt.Sprintf("Terminal server failed: %v", err))
			} else {
				activityFn("info", fmt.Sprintf("Terminal server listening on port %d", ccTerminalPort))
			}
		} else {
			activityFn("info", "Console (terminal) disabled — enable the 'console' permission + set a node passcode to allow remote terminal access")
		}
	}

	perms := loadNodePermissions()
	if perms.Desktop {
		if err := startVNCServer(); err != nil {
			activityFn("warning", fmt.Sprintf("VNC server failed: %v", err))
		} else {
			activityFn("info", fmt.Sprintf("VNC server listening on port %d", ccVNCPort))
		}

		// Start the H.264 desktop stream server alongside VNC when the node can
		// encode (ffmpeg + X). Clients that support H.264 use it; others fall
		// back to noVNC. A node without ffmpeg/X simply logs and stays on VNC
		// only (citadel-cli#338).
		if err := startH264Server(); err != nil {
			activityFn("info", fmt.Sprintf("H.264 stream unavailable (using VNC only): %v", err))
		} else {
			activityFn("info", fmt.Sprintf("H.264 stream server listening on port %d", ccH264Port))
		}
	}
}

// startTerminalServer starts the terminal server for remote SSH access.
// activityFn routes log messages through the TUI activity panel. It must
// not be nil — callers always pass one from ccOnNetworkConnect.
func startTerminalServer(orgID string, activityFn func(level, msg string)) error {
	if ccTerminalRunning.Load() {
		return nil // Already running
	}

	// Build configuration
	termCfg := terminal.DefaultConfig()
	termCfg.OrgID = orgID
	termCfg.AuthServiceURL = authServiceURL
	termCfg.Port = ccTerminalPort
	termCfg.PermissionSource = loadNodePermissionsStrict

	// Per-node passcode gate (aceteam#6524), same as the `citadel work` terminal
	// server: even after a valid token or same-owner mesh identity, a connection
	// must present the node passcode. Loaded fresh per connection so a rotated
	// passcode is honored without restarting the control center; fails closed.
	// (config is the internal/config package; the local terminal config is
	// termCfg to avoid shadowing it here.)
	termCfg.PasscodeVerifier = func(pin string) bool {
		return loadNodePermissions().VerifyPasscode(pin)
	}
	// Lets the reject response distinguish passcode_not_set from
	// passcode_invalid (citadel#753); see terminal.Config.PasscodeHasPasscode.
	termCfg.PasscodeHasPasscode = func() bool {
		return loadNodePermissions().HasPasscode()
	}

	// Create the caching token validator
	apiToken := ""
	if cfg := getDeviceConfigFromFile(); cfg != nil {
		apiToken = cfg.DeviceAPIToken
	}
	ccTerminalAuth = terminal.NewCachingTokenValidator(
		termCfg.AuthServiceURL,
		termCfg.OrgID,
		apiToken,
		termCfg.TokenRefreshInterval,
	)

	// Route validator log messages through the TUI activity log so token
	// fetch failures are visible (previously swallowed silently, making
	// 401 errors after re-pairing impossible to diagnose).
	ccTerminalAuth.SetLogFn(func(level, msg string) {
		activityFn(level, fmt.Sprintf("[terminal auth] %s", msg))
	})

	// Start the validator's background refresh
	if err := ccTerminalAuth.Start(); err != nil {
		return fmt.Errorf("failed to start token cache: %w", err)
	}

	// Create and start the server. Operate on a local until fully started, then
	// publish the pointer atomically so concurrent readers (the supervisor)
	// never observe a half-initialized server.
	srv := terminal.NewServer(termCfg, ccTerminalAuth)

	// Trust verified mesh peers on the VPN listener so `citadel connect <name>`
	// works with no platform-minted token (citadel #585). Additive: token path
	// preserved and takes precedence; localhost/LAN still requires a token.
	srv.SetMeshResolver(meshIdentityResolver{})

	// Suppress terminal server logging in TUI mode to prevent display corruption
	srv.SetSilent()

	if err := srv.Start(); err != nil {
		ccTerminalAuth.Stop()
		return fmt.Errorf("failed to start terminal server: %w", err)
	}
	ccTerminalServer.Store(srv)

	// Record which credentials the server was started with, so we can
	// detect when they change (e.g., after re-pairing) and restart.
	ccTerminalOrgID = orgID
	ccTerminalAPIToken = apiToken
	ccTerminalRunning.Store(true)

	// Attach the VPN listener so the terminal server is reachable over the
	// tsnet VPN. This is decoupled from the server lifecycle (issue #317): the
	// supervisor re-attaches it idempotently across tsnet reconnects.
	attachTerminalVPNListener()
	return nil
}

// stopTerminalServer stops the terminal server
func stopTerminalServer() {
	if !ccTerminalRunning.Load() {
		return
	}

	if ccTerminalAuth != nil {
		ccTerminalAuth.Stop()
	}

	if srv := ccTerminalServer.Load(); srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Stop(ctx)
	}

	ccTerminalRunning.Store(false)
	ccTerminalOrgID = ""
	ccTerminalAPIToken = ""

	// Closing the server closes its listeners; reset the VPN-attach tracking
	// so a subsequent start re-attaches cleanly (issue #317).
	ccVPNMu.Lock()
	if ccTerminalVPNListener != nil {
		_ = ccTerminalVPNListener.Close()
	}
	ccTerminalVPNListener = nil
	ccTerminalVPNIP = ""
	ccVPNMu.Unlock()
}

// startVNCServer starts the embedded VNC server for remote desktop access.
// It retries transient failures (e.g. screen capture init racing with display
// server startup) up to 3 times with exponential backoff.
func startVNCServer() error {
	ccDesktopLifecycleMu.Lock()
	defer ccDesktopLifecycleMu.Unlock()
	if ccVNCRunning.Load() {
		return nil
	}

	// Operate on a local until the server is fully started, then publish the
	// pointer atomically so the supervisor never observes a half-built server.
	srv := desktop.NewVNCServer(desktop.VNCServerConfig{
		Host:             "127.0.0.1",
		Port:             ccVNCPort,
		FPS:              10,
		PermissionSource: loadNodePermissionsStrict,
	})

	srv.SetSilent()

	// Retry with backoff for transient failures (display not ready yet).
	// Permanent failures (unsupported platform) bail immediately.
	const maxRetries = 3
	interval := 500 * time.Millisecond
	var lastErr error

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if err := srv.Start(); err != nil {
			lastErr = err
			// Permanent failure: platform doesn't support screen capture
			if strings.Contains(err.Error(), "not supported") {
				return fmt.Errorf("failed to start VNC server: %w", err)
			}
			if attempt < maxRetries {
				Log("VNC server start attempt %d/%d failed (retrying in %s): %v", attempt+1, maxRetries+1, interval, err)
				time.Sleep(interval)
				interval *= 2
				// Re-create server for retry since Start() sets running=false on failure
				srv = desktop.NewVNCServer(desktop.VNCServerConfig{
					Host:             "127.0.0.1",
					Port:             ccVNCPort,
					FPS:              10,
					PermissionSource: loadNodePermissionsStrict,
				})
				srv.SetSilent()
				continue
			}
			return fmt.Errorf("failed to start VNC server after %d attempts: %w", maxRetries+1, lastErr)
		}
		break
	}

	ccVNCServer.Store(srv)
	ccVNCRunning.Store(true)

	// Attach the VPN listener so the VNC server is reachable over the tsnet
	// VPN. The heartbeat's vnc_port is set from inside the attach helper so it
	// reflects actual VPN-listener reachability, not just localhost server
	// state (issue #317).
	attachVNCVPNListener()
	return nil
}

// stopVNCServer stops the embedded VNC server
func stopVNCServer() {
	ccDesktopLifecycleMu.Lock()
	defer ccDesktopLifecycleMu.Unlock()
	if !ccVNCRunning.Load() {
		return
	}
	if srv := ccVNCServer.Load(); srv != nil {
		srv.Stop()
	}
	ccVNCRunning.Store(false)
	platform.ClearEmbeddedVNCPort()

	// Closing the server closes its listeners; reset the VPN-attach tracking
	// so a subsequent start re-attaches cleanly (issue #317).
	ccVPNMu.Lock()
	if ccVNCVPNListener != nil {
		_ = ccVNCVPNListener.Close()
	}
	ccVNCVPNListener = nil
	ccVNCVPNIP = ""
	ccVPNMu.Unlock()
}

// startH264Server starts the embedded H.264 desktop stream server for remote
// desktop video over the mesh (citadel-cli#338). It returns an error (and does
// not mark itself running) when the node cannot encode H.264 (no ffmpeg or X),
// so the caller leaves the node on VNC only and clients fall back to noVNC.
func startH264Server() error {
	ccDesktopLifecycleMu.Lock()
	defer ccDesktopLifecycleMu.Unlock()
	if ccH264Running.Load() {
		return nil
	}

	srv := deskstream.NewServer(deskstream.Config{
		Host:             "127.0.0.1",
		Port:             ccH264Port,
		FPS:              15,
		PermissionSource: loadNodePermissionsStrict,
	})
	srv.SetSilent()

	if err := srv.Start(); err != nil {
		return fmt.Errorf("failed to start H.264 server: %w", err)
	}

	ccH264Server.Store(srv)
	ccH264Running.Store(true)

	// Attach the VPN listener so the stream is reachable over the tsnet mesh,
	// mirroring the VNC exposure (issue #317 self-healing semantics).
	attachH264VPNListener()
	return nil
}

// stopH264Server stops the embedded H.264 stream server.
func stopH264Server() {
	ccDesktopLifecycleMu.Lock()
	defer ccDesktopLifecycleMu.Unlock()
	if !ccH264Running.Load() {
		return
	}
	if srv := ccH264Server.Load(); srv != nil {
		srv.Stop()
	}
	ccH264Running.Store(false)

	ccVPNMu.Lock()
	if ccH264VPNListener != nil {
		_ = ccH264VPNListener.Close()
	}
	ccH264VPNListener = nil
	ccH264VPNIP = ""
	ccVPNMu.Unlock()
}

// h264VPNHealthyLocked reports whether the H.264 VPN listener is currently
// attached and live. Caller must hold ccVPNMu.
func h264VPNHealthyLocked() bool {
	return ccH264VPNListener != nil && !ccH264VPNListener.isDead()
}

// attachH264VPNListener (re)binds the H.264 server's tsnet VPN listener
// idempotently, mirroring attachVNCVPNListener (issue #317). Safe to call
// repeatedly: it no-ops when a live listener is attached and replaces a dead
// one.
func attachH264VPNListener() {
	ccVPNMu.Lock()
	defer ccVPNMu.Unlock()
	if !ccDesktopAllowedFn() {
		revokeDesktopVPNListenersLocked()
		return
	}

	srv := ccH264Server.Load()
	if !ccH264Running.Load() || srv == nil {
		return
	}

	if h264VPNHealthyLocked() {
		return
	}

	if !isConnectedFn() {
		return
	}

	if ccH264VPNListener != nil {
		_ = ccH264VPNListener.Close()
		srv.RemoveListener(ccH264VPNListener)
		ccH264VPNListener = nil
		ccH264VPNIP = ""
	}

	vpnPort := fmt.Sprintf("%d", ccH264Port)
	rawLn, vpnIP, err := listenVPNFn("tcp", vpnPort)
	if err != nil {
		Log("H.264 server VPN listener failed (localhost-only): %v", err)
		return
	}

	vpnLn := &vpnListener{Listener: rawLn}
	srv.AddListener(vpnLn)
	ccH264VPNListener = vpnLn
	ccH264VPNIP = vpnIP
	Log("H.264 server VPN listener on %s:%s", vpnIP, vpnPort)
}

// vncVPNHealthyLocked reports whether the VNC VPN listener is currently
// attached and live. Caller must hold ccVPNMu.
func vncVPNHealthyLocked() bool {
	return ccVNCVPNListener != nil && !ccVNCVPNListener.isDead()
}

// terminalVPNHealthyLocked reports whether the terminal VPN listener is
// currently attached and live. Caller must hold ccVPNMu.
func terminalVPNHealthyLocked() bool {
	return ccTerminalVPNListener != nil && !ccTerminalVPNListener.isDead()
}

// attachVNCVPNListener (re)binds the VNC server's tsnet VPN listener,
// idempotently. It is safe to call repeatedly: it no-ops when a live listener
// is already attached, and it tears down and replaces a dead one (e.g. a
// listener whose tsnet binding was torn down by a reconnect — including the
// same-IP blip where the node returns to the same tailnet address). See issue
// #317.
//
// The VNC server is only managed when desktop permission is enabled, so callers
// gate on perms.Desktop before starting the server; this helper assumes the
// server object exists (ccVNCServer.Load() != nil && ccVNCRunning.Load()).
func attachVNCVPNListener() {
	ccVPNMu.Lock()
	defer ccVPNMu.Unlock()
	if !ccDesktopAllowedFn() {
		revokeDesktopVPNListenersLocked()
		return
	}

	// Load the server pointer once and use the local for every method call: a
	// concurrent stopVNCServer could otherwise swap it between the nil-check and
	// AddListener (issue #319 data race).
	srv := ccVNCServer.Load()
	if !ccVNCRunning.Load() || srv == nil {
		return
	}

	// A live listener is already attached — make sure the heartbeat reflects
	// reachability and return.
	if vncVPNHealthyLocked() {
		platform.SetEmbeddedVNCPort(ccVNCPort)
		return
	}

	// No live VPN listener: the desktop is unreachable over the tailnet, so the
	// heartbeat's vnc_port must report 0 (issue #317 requirement). Clear it now
	// even if we cannot rebind yet (e.g. still disconnected); a successful
	// re-attach below sets it back.
	platform.ClearEmbeddedVNCPort()

	if !isConnectedFn() {
		return
	}

	// Replace any dead listener before rebinding (don't leak it).
	if ccVNCVPNListener != nil {
		_ = ccVNCVPNListener.Close()
		srv.RemoveListener(ccVNCVPNListener)
		ccVNCVPNListener = nil
		ccVNCVPNIP = ""
	}

	vpnPort := fmt.Sprintf("%d", ccVNCPort)
	rawLn, vpnIP, err := listenVPNFn("tcp", vpnPort)
	if err != nil {
		Log("VNC server VPN listener failed (localhost-only): %v", err)
		platform.ClearEmbeddedVNCPort()
		return
	}

	vpnLn := &vpnListener{Listener: rawLn}
	srv.AddListener(vpnLn)
	ccVNCVPNListener = vpnLn
	ccVNCVPNIP = vpnIP
	platform.SetEmbeddedVNCPort(ccVNCPort)
	Log("VNC server VPN listener on %s:%s", vpnIP, vpnPort)
}

// attachTerminalVPNListener (re)binds the terminal server's tsnet VPN listener,
// idempotently. See attachVNCVPNListener for the contract. Issue #317.
func attachTerminalVPNListener() {
	ccVPNMu.Lock()
	defer ccVPNMu.Unlock()

	// Load the server pointer once; see attachVNCVPNListener for why (issue #319).
	srv := ccTerminalServer.Load()
	if !ccTerminalRunning.Load() || srv == nil {
		return
	}

	if terminalVPNHealthyLocked() {
		return
	}

	if !isConnectedFn() {
		return
	}

	if ccTerminalVPNListener != nil {
		_ = ccTerminalVPNListener.Close()
		srv.RemoveListener(ccTerminalVPNListener)
		ccTerminalVPNListener = nil
		ccTerminalVPNIP = ""
	}

	vpnPort := fmt.Sprintf("%d", ccTerminalPort)
	rawLn, vpnIP, err := listenVPNFn("tcp", vpnPort)
	if err != nil {
		Log("terminal server VPN listener failed (localhost-only): %v", err)
		return
	}

	vpnLn := &vpnListener{Listener: rawLn}
	srv.AddListener(vpnLn)
	ccTerminalVPNListener = vpnLn
	ccTerminalVPNIP = vpnIP
	Log("terminal server VPN listener on %s:%s", vpnIP, vpnPort)
}

// vpnListenersHealthy reports whether the VPN listeners that should be attached
// (given the running servers) are currently attached and live. The supervisor
// uses it to decide whether a re-attach is needed. A listener is unhealthy if
// it is missing or its accept loop saw the underlying tsnet listener get torn
// down (issue #317). VNC is only considered when its server is running (which
// itself is gated on desktop permission at start time).
func vpnListenersHealthy() bool {
	ccVPNMu.Lock()
	defer ccVPNMu.Unlock()

	if ccTerminalRunning.Load() && !terminalVPNHealthyLocked() {
		return false
	}
	if ccVNCRunning.Load() && !vncVPNHealthyLocked() {
		return false
	}
	if ccH264Running.Load() && !h264VPNHealthyLocked() {
		return false
	}
	return true
}

// ccSuperviseVPNListeners runs for the lifetime of the control center and
// self-heals the VNC + terminal VPN listeners across tsnet reconnects (issue
// #317).
//
// tsnet does not expose an explicit reconnect event: network.IsGlobalConnected
// polls the backend state, and on the "context deadline exceeded" blip the
// listener bound to the old tailnet IP is silently torn down while the server
// keeps running. So instead of hooking an event, this supervisor polls and
// reacts to the transition to connected, plus a steady-state health check that
// also covers the issue's "display==available && vnc_port==0" self-heal
// trigger (a VNC server that is running but has no reachable VPN listener).
//
// Re-attach is idempotent (see attach* helpers): a healthy listener is left
// alone, a dead one is replaced.
func ccSuperviseVPNListeners(ctx context.Context, activityFn func(level, msg string)) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	wasConnected := isConnectedFn()
	wasDesktopAllowed := ccDesktopAllowedFn()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		connected := isConnectedFn()
		desktopAllowed := ccDesktopAllowedFn()
		if !desktopAllowed {
			stopDesktopServersForPermissionLoss()
			wasDesktopAllowed = false
		}

		// Nothing to manage while disconnected. Listeners bound to the old IP
		// are already dead; we re-attach on the transition back to connected.
		if !connected {
			wasConnected = false
			continue
		}
		if desktopAllowed && !wasDesktopAllowed {
			if err := startVNCServer(); err != nil {
				Log("Desktop server unavailable after permission grant: %v", err)
			}
			if err := startH264Server(); err != nil {
				Log("H.264 stream unavailable after permission grant: %v", err)
			}
			wasDesktopAllowed = true
		}

		// React to a transition into connected (startup reconnect or a
		// mid-session tsnet recovery), or to a steady-state where a running
		// server's VPN listener has gone unreachable (display available but
		// vnc_port effectively 0).
		if !wasConnected || !vpnListenersHealthy() {
			if ccTerminalRunning.Load() {
				attachTerminalVPNListener()
			}
			if desktopAllowed && ccVNCRunning.Load() {
				before := platform.EmbeddedVNCPort()
				attachVNCVPNListener()
				if activityFn != nil && before == 0 && platform.EmbeddedVNCPort() != 0 {
					activityFn("info", "Desktop VPN listener re-established after network reconnect")
				}
			}
			if desktopAllowed && ccH264Running.Load() {
				attachH264VPNListener()
			}
		}

		wasConnected = true
	}
}

// buildChatConfig constructs ChatPageConfig from device config and manifest.
// Returns a zero-value config if credentials are not yet available — the
// ChatPage handles this gracefully by showing an error on activation.
func buildChatConfig() controlcenter.ChatPageConfig {
	deviceConfig := getDeviceConfigFromFile()
	if deviceConfig == nil || deviceConfig.DeviceAPIToken == "" {
		return controlcenter.ChatPageConfig{}
	}

	apiBaseURL := deviceConfig.APIBaseURL
	if apiBaseURL == "" {
		apiBaseURL = authServiceURL
	}

	orgID := deviceConfig.OrgID
	if orgID == "" {
		if manifest, _, err := findAndReadManifest(); err == nil {
			orgID = manifest.Node.OrgID
		}
	}

	nodeName, _ := os.Hostname()
	nodeID := nodeName
	if netStatus, err := network.GetGlobalStatus(context.Background()); err == nil && netStatus.Connected {
		if netStatus.Hostname != "" {
			nodeName = netStatus.Hostname
		}
		if netStatus.NodeID != "" {
			nodeID = netStatus.NodeID
		}
	}

	return controlcenter.ChatPageConfig{
		APIBaseURL: apiBaseURL,
		APIToken:   deviceConfig.DeviceAPIToken,
		OrgID:      orgID,
		NodeID:     nodeID,
		NodeName:   nodeName,
	}
}

// buildTeamChatConfig constructs TeamChatPageConfig for the Team Chat page.
// The credential chain mirrors `citadel mcp`: ACETEAM_API_KEY env var, then
// the aceteam_api_key config.yaml field, then the device token. The device
// token is currently scope-denied on Team Chat routes (the page renders
// setup guidance in that case) — see aceteam-ai/citadel-cli#495.
func buildTeamChatConfig() controlcenter.TeamChatPageConfig {
	apiBaseURL := authServiceURL
	var configKey, deviceToken string
	if deviceConfig := getDeviceConfigFromFile(); deviceConfig != nil {
		if deviceConfig.APIBaseURL != "" {
			apiBaseURL = deviceConfig.APIBaseURL
		}
		configKey = deviceConfig.AceteamAPIKey
		deviceToken = deviceConfig.DeviceAPIToken
	}

	token, source := teamchat.ResolveToken(os.Getenv("ACETEAM_API_KEY"), configKey, deviceToken)
	return controlcenter.TeamChatPageConfig{
		APIBaseURL:  apiBaseURL,
		Token:       token,
		TokenSource: source,
	}
}

// getOrgIDFromConfig gets the organization ID from manifest or device config
func getOrgIDFromConfig() string {
	// Try manifest first
	if manifest, _, err := findAndReadManifest(); err == nil && manifest.Node.OrgID != "" {
		return manifest.Node.OrgID
	}
	// Try device config
	if deviceConfig := getDeviceConfigFromFile(); deviceConfig != nil && deviceConfig.OrgID != "" {
		return deviceConfig.OrgID
	}
	return ""
}

// gatherControlCenterData collects all data for the control center
func gatherControlCenterData() (controlcenter.StatusData, error) {
	data := controlcenter.StatusData{
		Version: Version,
	}

	// Load manifest
	manifest, configDir, _ := findAndReadManifest()
	if manifest != nil {
		data.NodeName = manifest.Node.Name
		data.OrgID = manifest.Node.OrgID
	}

	// Load user info from device config
	if deviceConfig := getDeviceConfigFromFile(); deviceConfig != nil {
		data.UserEmail = deviceConfig.UserEmail
		data.UserName = deviceConfig.UserName
		if data.OrgID == "" && deviceConfig.OrgID != "" {
			data.OrgID = deviceConfig.OrgID
		}
		if data.OrgName == "" && deviceConfig.OrgName != "" {
			data.OrgName = deviceConfig.OrgName
		}
	}

	// Get hostname if not in manifest
	if data.NodeName == "" {
		data.NodeName, _ = os.Hostname()
	}

	// System vitals - Memory
	if v, err := mem.VirtualMemory(); err == nil {
		data.MemoryPercent = v.UsedPercent
		data.MemoryUsed = formatBytes(v.Used)
		data.MemoryTotal = formatBytes(v.Total)
	}

	// System vitals - CPU
	if percentages, err := status.CPUPercent(200*time.Millisecond, false); err == nil && len(percentages) > 0 {
		data.CPUPercent = percentages[0]
	}

	// System vitals - Disk
	if d, err := disk.Usage("/"); err == nil {
		data.DiskPercent = d.UsedPercent
		data.DiskUsed = formatBytes(d.Used)
		data.DiskTotal = formatBytes(d.Total)
	}

	// GPU info
	if detector, err := platform.GetGPUDetector(); err == nil && detector.HasGPU() {
		if gpus, err := detector.GetGPUInfo(); err == nil && len(gpus) > 0 {
			gpu := gpus[0]
			data.GPUName = gpu.Name
			data.GPUMemory = gpu.Memory
			data.GPUTemp = gpu.Temperature
			if gpu.Utilization != "" {
				utilStr := strings.TrimSuffix(gpu.Utilization, "%")
				if util, err := strconv.ParseFloat(utilStr, 64); err == nil {
					data.GPUUtilization = util
				}
			}
		}
	}

	// Network status - check connection state without blocking
	if network.HasState() {
		// Check if already connected (don't try to reconnect, that blocks)
		if network.IsGlobalConnected() {
			data.Connected = true

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			if status, err := network.GetGlobalStatus(ctx); err == nil {
				data.NodeIP = status.IPv4
				data.HeadscaleNodeID = status.NodeID
				if data.NodeName == "" {
					data.NodeName = status.Hostname
				}
			}
			cancel()

			// Get peers (with short timeout)
			ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
			myIP, _ := network.GetGlobalIPv4()
			if peers, err := network.GetGlobalPeers(ctx2); err == nil {
				for _, peer := range peers {
					if peer.IP != myIP {
						peerInfo := controlcenter.PeerInfo{
							Hostname: peer.Hostname,
							IP:       peer.IP,
							Online:   peer.Online,
						}

						// Skip ping for now to avoid blocking
						data.Peers = append(data.Peers, peerInfo)
					}
				}
			}
			cancel2()
		}
	}

	// Services
	if manifest != nil && configDir != "" {
		for _, service := range manifest.Services {
			svcInfo := controlcenter.ServiceInfo{
				Name:    service.Name,
				Status:  "stopped",
				Managed: true,
			}

			fullComposePath := filepath.Join(configDir, service.ComposeFile)
			if _, err := os.Stat(fullComposePath); err == nil {
				if state, err := composeServiceState(fullComposePath, service.Name); err == nil {
					svcInfo.Status = state.State
					if state.Running && state.Container != nil && state.Container.Status != "" {
						svcInfo.Uptime = extractUptime(state.Container.Status)
					}
				}
			}

			data.Services = append(data.Services, svcInfo)
		}
	}

	// Surface inference engines running on this node that citadel did NOT
	// start (citadel #657) — e.g. ollama installed via its own `curl | sh`
	// script. Without this, an engine like that is invisible in the console
	// (which only walked citadel.yaml `services:` above) while the platform's
	// inference_nodes still lists the node as serving it, so the two screens
	// disagreed and the operator had no way to tell which was lying. Reuses
	// status.DiscoverLocalEngines — the SAME probe the heartbeat, `citadel
	// chat`, and the gateway chat router already use to decide what a node is
	// serving — so this pane agrees with the rest of the fleet instead of
	// running a second, possibly-divergent detection sweep.
	// 5s mirrors enrichServiceFootprints' budget below: DiscoverLocalEngines
	// probes each running managed engine sequentially at up to
	// status.ModelDiscoveryTimeout (2s) apiece, so this comfortably covers the
	// realistic case (1-2 engines running) without letting a wedged engine
	// stall this 15s-cadence refresh for the worst-case count.
	discCtx, discCancel := context.WithTimeout(context.Background(), 5*time.Second)
	discovered := status.DiscoverLocalEngines(discCtx)
	discCancel()
	data.Services = mergeDetectedEngines(data.Services, discovered)

	// Enrich running services with their live resource footprint (CPU/RAM/VRAM/
	// GPU) and a footprint-derived idle label, then roll up a one-line managed
	// summary (citadel #421). This is what makes the services panel resource-
	// aware: a heavy-and-idle container (the diffusers eviction candidate) is now
	// visible and highlighted instead of a bare "running".
	enrichServiceFootprints(&data)

	// Detect system tailscale (dual connection)
	running, ip, name, sameNetwork := controlcenter.DetectSystemTailscale(nexusURL)
	data.SystemTailscaleRunning = running
	data.SystemTailscaleIP = ip
	data.SystemTailscaleName = name
	data.DualConnection = running && sameNetwork && data.Connected

	// Worker status
	ccWorkerMu.Lock()
	data.WorkerRunning = ccWorkerRunning
	data.WorkerQueue = ccWorkerQueue
	ccWorkerMu.Unlock()
	applyControlCenterWorkerDetail(&data)

	// Demo server URL (always running when control center is active)
	data.DemoServerURL = fmt.Sprintf("http://localhost:%d", ccDemoPort)

	// Terminal server URL (only shown when running and connected)
	if ccTerminalRunning.Load() {
		data.TerminalServerURL = fmt.Sprintf("ws://localhost:%d/terminal", ccTerminalPort)
	}

	return data, nil
}

// mergeDetectedEngines combines the manifest-derived managed service rows
// with engines status.DiscoverLocalEngines found running on this node
// (citadel #657). A discovered engine already represented by a managed row —
// matched by name, case-insensitively — is never double-listed;
// managedProbeEngines' names (vllm/ollama/llamacpp/bonsai/unlimited-ocr) are
// exactly the citadel.yaml service names for the embedded engines, so name is
// a reliable de-dupe key. Every remaining discovered engine is appended as an
// unmanaged row (Managed=false, Status="running") carrying the model(s) it is
// currently serving, so the console shows it distinctly instead of it being
// invisible.
//
// Name-matched engines split on whether the MANAGED row is actually running
// (citadel #804): DiscoverLocalEngines' liveness check
// (status.enginePortIfRunning) falls back to nativesvc.IsNativeServiceServing
// — a raw "does something answer this engine's port" probe — independent of
// composeServiceState (docker compose ps), which is the ONLY thing that sets a
// managed row's Status above. So a managed row can read "stopped" while a live
// signal for the same name exists (e.g. citadel.yaml declares "ollama" but its
// compose stack isn't running, while a separately-started native ollama
// answers on the same port). Dropping that live signal because the name
// already "exists" silently hid a serving engine. When the managed row is NOT
// running, the discovered signal UPGRADES it in place instead: Status flips to
// "running", Models is attached, and Managed flips to false so the console
// renders it as a detected/native instance rather than implying citadel's own
// compose stack is up. When the managed row IS running, it wins unchanged —
// composeServiceState is already authoritative for that case.
//
// No I/O, so the merge/de-dupe/upgrade decision is unit-testable without
// docker, a live engine, or a manifest file. NOT allocation-pure, though: an
// upgrade mutates the matched element of `managed` in place (out shares
// managed's backing array until an append grows it), so the caller's slice
// header can be reassigned from the return value but its already-existing
// elements may already reflect the upgrade too. The single call site
// (`data.Services = mergeDetectedEngines(data.Services, ...)`) relies on
// exactly this, not a defensive copy.
func mergeDetectedEngines(managed []controlcenter.ServiceInfo, discovered []status.LocalEngine) []controlcenter.ServiceInfo {
	indexByName := make(map[string]int, len(managed))
	for i, svc := range managed {
		indexByName[strings.ToLower(svc.Name)] = i
	}

	out := managed
	for _, eng := range discovered {
		key := strings.ToLower(eng.Name)
		if idx, ok := indexByName[key]; ok {
			if out[idx].Status == "running" {
				// Managed compose is already running — it wins, no change.
				continue
			}
			// Live signal for a declared-but-not-compose-running engine:
			// upgrade the row instead of silently dropping it.
			out[idx].Status = "running"
			out[idx].Managed = false
			out[idx].Models = eng.Models
			continue
		}
		out = append(out, controlcenter.ServiceInfo{
			Name:    eng.Name,
			Status:  "running",
			Managed: false,
			Models:  eng.Models,
		})
		indexByName[key] = len(out) - 1
	}
	return out
}

// ccFootprintIdleTracker is the long-lived footprint-derived idle tracker for
// the Control Center refresh path (citadel #421). It MUST be a package-level
// singleton: idle duration accumulates across refreshes from a container's
// first-inactive timestamp, so a fresh tracker per refresh would never cross the
// idle threshold and the heavy-and-idle warning would never fire.
var ccFootprintIdleTracker = status.NewFootprintIdleTracker()

// enrichServiceFootprints attaches a live resource footprint + idle label to
// each running service in data, and computes the one-line managed summary. It
// makes a single batched footprint collection for all running services (one
// stats call + one nvidia-smi pair), then formats per-service.
func enrichServiceFootprints(data *controlcenter.StatusData) {
	// Collect candidate container names for running services only. Note this
	// is NOT filtered to Managed rows — a detected/unmanaged row (citadel
	// #657) still gets a per-row footprint; applyServiceFootprints is what
	// keeps it out of the managed TOTAL (citadel #805).
	var names []string
	nameToIdx := map[string]int{}
	for i := range data.Services {
		if data.Services[i].Status != "running" {
			continue
		}
		for _, cn := range []string{"citadel-" + data.Services[i].Name, data.Services[i].Name} {
			if _, dup := nameToIdx[cn]; dup {
				continue
			}
			nameToIdx[cn] = i
			names = append(names, cn)
		}
	}
	if len(names) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	footprints := status.CollectFootprints(ctx, names)

	applyServiceFootprints(data, nameToIdx, footprints, ccFootprintIdleTracker)
}

// applyServiceFootprints attaches a footprint/idle label to every running row
// in data.Services that a pre-collected footprints map resolved (keyed by
// candidate container name, via nameToIdx), and rolls up the one-line
// "managed: RAM .../VRAM ..." summary.
//
// Unmanaged rows (Managed=false — a detected engine citadel did not start,
// citadel #657) still get their own per-row Footprint/IdleLabel/HeavyAndIdle,
// but their RAM/VRAM is deliberately excluded from the summed total (citadel
// #805): that summary is read as "what citadel itself is using", and an
// engine running under its own bare container name (e.g. an official Ollama
// install answering on the port citadel.yaml also declares) is not citadel's
// usage to report.
//
// Split out from enrichServiceFootprints so the roll-up/exclusion logic is
// unit-testable against a fixed footprints map, without docker or nvidia-smi.
func applyServiceFootprints(
	data *controlcenter.StatusData,
	nameToIdx map[string]int,
	footprints map[string]status.ServiceFootprint,
	idleTracker *status.FootprintIdleTracker,
) {
	var totalRAM, totalVRAM uint64
	var anyGPU bool
	for cn, fp := range footprints {
		idx, ok := nameToIdx[cn]
		if !ok {
			continue
		}
		// Skip a candidate name that resolved to no container (bare name when
		// the "citadel-" variant is the real one).
		if fp.CPUPercent < 0 && fp.RAMBytes == 0 && fp.VRAMBytes == 0 {
			continue
		}
		fpCopy := fp
		idle := idleTracker.Observe(cn, &fpCopy)
		data.Services[idx].Footprint = status.FormatFootprint(&fpCopy)
		data.Services[idx].IdleLabel = status.FormatIdleLabel(&idle)
		data.Services[idx].HeavyAndIdle = status.IsHeavyAndIdle(&fpCopy, &idle)

		if !data.Services[idx].Managed {
			continue
		}
		totalRAM += fpCopy.RAMBytes
		totalVRAM += fpCopy.VRAMBytes
		if fpCopy.HasGPU {
			anyGPU = true
		}
	}

	// One-line node roll-up: "managed: RAM 13G/62G · VRAM 21G/24G".
	summary := "managed: RAM " + status.FormatBytesGB(totalRAM)
	if data.MemoryTotal != "" {
		summary += "/" + data.MemoryTotal
	}
	if anyGPU {
		summary += " · VRAM " + status.FormatBytesGB(totalVRAM)
		if data.GPUMemory != "" {
			summary += "/" + data.GPUMemory
		}
	}
	data.ManagedSummary = summary
}

// extractUptime tries to extract uptime from docker status string like "Up 2 hours"
func extractUptime(status string) string {
	status = strings.ToLower(status)
	if uptime, found := strings.CutPrefix(status, "up "); found {
		return uptime
	}
	return ""
}

// Admission and explicit adoption intent share the existing start guards.
func admitControlCenterServiceStart(configDir, name string, gpuCount func() int, adopt func(string) (string, bool)) (bool, error) {
	adopted := false
	err := withLocalServiceStartGuard(configDir, name, func() error {
		var err error
		adopted, err = serviceStartAdmissionForHost(name, gpuCount, adopt)
		if err != nil || !adopted {
			return err
		}
		return clearAdoptedServiceStoppedMarker(configDir, name)
	})
	return adopted, err
}

// ccStartService starts a service by name
func ccStartService(name string) error {
	return ccStartServiceForHost(name, platform.NvidiaGPUCountForCompose)
}

func ccStartServiceForHost(name string, gpuCount func() int) error {
	return ccStartServiceForHostWithAdoption(name, gpuCount, adoptExternalEngineForStart)
}

func ccStartServiceForHostWithAdoption(name string, gpuCount func() int, adopt func(string) (string, bool)) error {
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		return err
	}

	for _, service := range manifest.Services {
		if service.Name == name {
			// Existing manifest entries need the same host checks as CLI starts.
			// Refuse unsupported CUDA engines and reconcile CPU-capable compose
			// before runtime effects or clearing the durable stopped marker.
			if adopted, err := admitControlCenterServiceStart(configDir, name, gpuCount, adopt); adopted || err != nil {
				return err
			}
			// Preflight (citadel #767): this is the literal repro from the
			// issue (TUI "Starting ollama..." -> "Failed to start ollama:
			// exec: \"docker\": executable file not found in $PATH") --
			// composeCommand below execs the resolved engine binary directly
			// with no prior check. Refuse ONLY when the CLI is missing (that
			// exec would fail immediately anyway); a daemon that failed to
			// answer the preflight's probe is logged as a warning and the
			// start proceeds, since it may simply be slow and the compose-up
			// call below already surfaces docker's own error if it truly is
			// unreachable -- see platform.PreflightDockerStart. ccStopService
			// deliberately carries no equivalent check: a stop that can't
			// reach docker is already a no-op (nothing to stop), not the
			// silent "start reported nothing wrong" failure mode this issue
			// is about. Resolved once and reused below (composeCommandFor)
			// so this doesn't re-probe the runtime a second time.
			rt := catalog.SelectContainerRuntime()
			if refuseErr, warning := platform.PreflightDockerStart(rt.EngineBin); refuseErr != nil {
				return fmt.Errorf("cannot start %s: %s", name, refuseErr)
			} else if warning != "" {
				clilog.Writef("warning", "docker preflight for %s: %s", name, warning)
			}
			// Clear the durable stopped marker FIRST (mirrors liveModuleOps.Start):
			// an explicit start restores start-on-boot even if the compose up below
			// fails transiently. Best-effort: the service is in the manifest (we
			// just found it), so a failure here is unexpected but must not block
			// the start.
			return withLocalServiceStartGuard(configDir, name, func() error {
				// Keep compose publication under the existing pointer/reservation locks.
				if err := reconcileHostComposeForStart(name, filepath.Join(configDir, service.ComposeFile), gpuCount); err != nil {
					return err
				}
				// A build-based embedded service needs its build context here too:
				// reconcileHostComposeForStart returns early for CUDA-only services
				// (unlimited-ocr), so this start path would otherwise compose-up
				// against a missing services/<name>/ directory.
				if err := ensureAuxFilesForStart(name, filepath.Join(configDir, service.ComposeFile)); err != nil {
					return err
				}
				_ = setServiceDesiredStatus(configDir, name, "")
				// Transitional (#528): drop any container still under the legacy
				// "citadel-<name>" project so the no-`-p` up below does not conflict
				// on the pinned container_name.
				removeLegacyCitadelProject(name)
				fullComposePath := filepath.Join(configDir, service.ComposeFile)
				// Include the least-privilege sandbox override when present so a
				// TUI-installed untrusted module also starts hardened here (the
				// override would otherwise be bypassed by this start site).
				// No -p: the default compose project (dir basename, "services") is the
				// standardized convention shared with the boot/run/stop/job paths and
				// the no-`-p` status reads (#528).
				if err := rt.PreflightNetworkNone(fullComposePath); err != nil {
					return fmt.Errorf("cannot start %s: %w", name, err)
				}
				composeArgs := composeFileArgs(fullComposePath, fullComposePath)
				composeArgs = append(composeArgs, "up", "-d")
				// Warn (never refuse) when an embedded engine will be published on
				// all interfaces (aceteam-ai/citadel-cli#1023) so a TUI-started
				// `bind: all` (or ollama's default) engine isn't silently exposed.
				if w := serviceBindExposureWarning(service, configDir); w != "" {
					clilog.Writef("warning", "%s", w)
				}
				// composeCommand injects the citadel-owned host ports so the
				// ${CITADEL_*_HOST_PORT:?...} guard resolves; without this the TUI
				// start button dies for llamacpp/vllm/extraction/diffusers on
				// v2.57.0 (#426). composeEnvForService additionally supplies the
				// #1023 CITADEL_<SVC>_BIND entry so a `bind: all` engine started
				// from the TUI is not silently reverted to loopback.
				// aceteam-ai/citadel-cli#2067: refuse the up itself when the workspace
				// cannot be resolved; the compose run must not fall back to a
				// compose ${CITADEL_WORKSPACE:-...} home default. The durable-marker
				// clear above already happened (it must run even when the compose
				// call fails transiently).
				if err := requireWorkspaceForComposeUp(); err != nil {
					return fmt.Errorf("cannot start %s: %w", name, err)
				}
				ccCmd := composeCommandFor(rt, composeArgs...)
				ccCmd.Env = composeEnvForService(name)
				// GPU admission and the post-start placement check, as on
				// every other start path.
				return gpuAdmittedStart(configDir, name, service, true, ccCmd.Run)
			})
		}
	}

	return fmt.Errorf("service not found: %s", name)
}

// ccStopService stops a service by name
func ccStopService(name string) error {
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		return err
	}

	for _, service := range manifest.Services {
		if service.Name == name {
			// Mark durably stopped FIRST (mirrors liveModuleOps.Stop): even if the
			// compose down below is interrupted, a worker restart / reboot will not
			// resurrect the service (cmd/work.go and cmd/run.go skip services with
			// desired_status: stopped). This is also what makes the TUI stop
			// survive `citadel work` restarting managed services (#528).
			if err := setServiceDesiredStatus(configDir, name, "stopped"); err != nil {
				return err
			}
			fullComposePath := filepath.Join(configDir, service.ComposeFile)
			// No -p: production containers run under the default compose project
			// (dir basename, "services"). The old `-p citadel-<name>` down matched
			// zero containers and exited 0 -- the silent no-op of #528.
			downArgs := append(composeFileArgs(fullComposePath, fullComposePath), "down")
			cmd := composeCommand(downArgs...)
			runErr := cmd.Run()
			// Transitional (#528): also remove containers a pre-fix start left
			// under the legacy "citadel-<name>" project, which the no-`-p` down
			// above cannot see.
			removeLegacyCitadelProject(name)
			if runErr == nil {
				afterOperatorStop(configDir, name, true)
			}
			return runErr
		}
	}

	return fmt.Errorf("service not found: %s", name)
}

// ccRestartService restarts a service by name
func ccRestartService(name string) error {
	return ccRestartServiceForHost(name, platform.NvidiaGPUCountForCompose)
}

func ccRestartServiceForHost(name string, gpuCount func() int) error {
	return ccRestartServiceForHostWithAdoption(name, gpuCount, adoptExternalEngineForStart)
}

func ccRestartServiceForHostWithAdoption(name string, gpuCount func() int, adopt func(string) (string, bool)) error {
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		return err
	}

	for _, service := range manifest.Services {
		if service.Name == name {
			// Existing manifest entries need the same host checks as CLI starts.
			// Refuse unsupported CUDA engines and reconcile CPU-capable compose
			// before runtime effects or clearing the durable stopped marker.
			if adopted, err := admitControlCenterServiceStart(configDir, name, gpuCount, adopt); adopted || err != nil {
				return err
			}
			// Preflight (citadel #767): same warn-and-proceed rationale as
			// ccStartService above.
			rt := catalog.SelectContainerRuntime()
			if refuseErr, warning := platform.PreflightDockerStart(rt.EngineBin); refuseErr != nil {
				return fmt.Errorf("cannot restart %s: %s", name, refuseErr)
			} else if warning != "" {
				clilog.Writef("warning", "docker preflight for %s: %s", name, warning)
			}
			// A restart expresses "keep this running": clear any durable stopped
			// marker so the service also starts on the next boot. Best-effort.
			return withLocalServiceStartGuard(configDir, name, func() error {
				// Keep compose publication under the existing pointer/reservation locks.
				if err := reconcileHostComposeForStart(name, filepath.Join(configDir, service.ComposeFile), gpuCount); err != nil {
					return err
				}
				// Restart can hit the same build-based service as start: materialize
				// the build context even though reconcileHostComposeForStart skipped
				// this CUDA-only service.
				if err := ensureAuxFilesForStart(name, filepath.Join(configDir, service.ComposeFile)); err != nil {
					return err
				}
				_ = setServiceDesiredStatus(configDir, name, "")
				// Transitional (#528): a container still under the legacy
				// "citadel-<name>" project is invisible to a no-`-p` `compose restart`
				// (silent no-op) AND conflicts with a no-`-p` up on the pinned
				// container_name. Remove it, then converge with `up -d
				// --force-recreate`, which restarts a default-project container and
				// (re)creates one when the legacy container was just removed --
				// `restart` alone would no-op in that case.
				removeLegacyCitadelProject(name)
				fullComposePath := filepath.Join(configDir, service.ComposeFile)
				// Warn (never refuse) on all-interfaces exposure, and inject the
				// #1023 CITADEL_<SVC>_BIND entry (via composeEnvForService) so a
				// restarted `bind: all` engine keeps its chosen interface instead of
				// being silently reverted to loopback.
				if w := serviceBindExposureWarning(service, configDir); w != "" {
					clilog.Writef("warning", "%s", w)
				}
				// aceteam-ai/citadel-cli#2067: refuse the force-recreate up itself when
				// the workspace cannot be resolved; it must not fall back to a
				// compose ${CITADEL_WORKSPACE:-...} home default. The durable-marker
				// clear above already happened (it must run even when the compose
				// call fails transiently).
				if err := requireWorkspaceForComposeUp(); err != nil {
					return fmt.Errorf("cannot restart %s: %w", name, err)
				}
				if err := rt.PreflightNetworkNone(fullComposePath); err != nil {
					return fmt.Errorf("cannot restart %s: %w", name, err)
				}
				restartArgs := append(composeFileArgs(fullComposePath, fullComposePath), "up", "-d", "--force-recreate")
				cmd := composeCommandFor(rt, restartArgs...)
				cmd.Env = composeEnvForService(name)
				return gpuAdmittedStart(configDir, name, service, true, cmd.Run)
			})
		}
	}

	return fmt.Errorf("service not found: %s", name)
}

// ccGetServiceDetail returns detailed information about a service
func ccGetServiceDetail(name string) *controlcenter.ServiceDetailInfo {
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		return nil
	}

	for _, service := range manifest.Services {
		if service.Name == name {
			fullComposePath := filepath.Join(configDir, service.ComposeFile)
			detail := &controlcenter.ServiceDetailInfo{
				ComposePath: service.ComposeFile,
			}

			// Get container info via docker compose ps (no -p: default project,
			// matching where production containers actually run, #528). The output
			// is project-wide, so it must be narrowed to this compose file's own
			// services before reading a container off it. Decoding the first
			// record showed another service's container here (#692).
			if state, err := composeServiceState(fullComposePath, service.Name); err == nil && state.Container != nil {
				container := state.Container
				if len(container.ID) > 12 {
					detail.ContainerID = container.ID[:12]
				} else {
					detail.ContainerID = container.ID
				}
				detail.Image = container.Image
				if container.Ports != "" {
					// Parse ports string like "0.0.0.0:8000->8000/tcp"
					detail.Ports = strings.Split(container.Ports, ", ")
				}
			}

			return detail
		}
	}

	return nil
}

// ccGetServiceLogs returns recent log lines for a service
func ccGetServiceLogs(name string) ([]string, error) {
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		return nil, err
	}

	for _, service := range manifest.Services {
		if service.Name == name {
			fullComposePath := filepath.Join(configDir, service.ComposeFile)
			// No -p: read logs from the default compose project, where production
			// containers actually run (#528).
			logArgs := append(composeFileArgs(fullComposePath, fullComposePath), "logs", "--tail", "50", "--no-color")
			cmd := composeCommand(logArgs...)
			output, err := cmd.Output()
			if err != nil {
				return nil, err
			}
			lines := strings.Split(string(output), "\n")
			// Filter out empty lines
			var result []string
			for _, line := range lines {
				if strings.TrimSpace(line) != "" {
					result = append(result, line)
				}
			}
			return result, nil
		}
	}

	return nil, fmt.Errorf("service not found: %s", name)
}

// ccAddService adds a new service to the manifest and extracts its compose file
func ccAddService(name string) error {
	configDir, err := localServiceConfigDir()
	if err != nil {
		return fmt.Errorf("failed to get config directory: %w", err)
	}
	return withLocalServiceStartGuardSource(configDir, name, func(source nodeDirSource) error {
		if _, _, err := findOrCreateManifestLockedAt(configDir, source); err != nil {
			return err
		}
		if err := ensureComposeFile(configDir, name); err != nil {
			return err
		}
		return addServiceToManifest(configDir, name)
	})
}

// ccGetConfiguredServices returns the list of services already configured in the manifest
func ccGetConfiguredServices() []string {
	manifest, _, err := findAndReadManifest()
	if err != nil {
		return nil
	}

	var configured []string
	for _, svc := range manifest.Services {
		configured = append(configured, svc.Name)
	}
	return configured
}

// ccStartDeviceAuthFlow starts the device authorization flow and returns the config
func ccStartDeviceAuthFlow() (*controlcenter.DeviceAuthConfig, error) {
	client := nexus.NewDeviceAuthClient(authServiceURL)
	return ccStartDeviceAuthIdentityFlowWith(func() (*nexus.DeviceCodeResponse, error) { return client.StartFlow(nil) }, time.Now, client.CheckTokenWithCSR,
		func(token *nexus.TokenResponse, code string, attempt *deviceAuthIdentityAttempt) error {
			return ccAcceptDeviceTokenWith(token, code, saveDeviceConfigToFile, func(accepted *nexus.TokenResponse, grant string) error {
				return ccRegisterDeviceTokenAs(accepted, grant, attempt)
			})
		})
}

func ccStartDeviceAuthIdentityFlowWith(start func() (*nexus.DeviceCodeResponse, error), now func() time.Time,
	check func(string, string) (*nexus.TokenResponse, error), connect func(*nexus.TokenResponse, string, *deviceAuthIdentityAttempt) error) (*controlcenter.DeviceAuthConfig, error) {
	if check == nil || connect == nil {
		return nil, errors.New("device identity authorization is unavailable")
	}
	config, err := ccStartDeviceAuthFlowWith(start, now)
	if err != nil {
		return nil, err
	}
	if config.DeviceCode == "" {
		return nil, errors.New("device authorization grant is missing")
	}
	attempt := prepareDeviceAuthIdentity()
	grant := config.DeviceCode
	poll := nexus.NewCSRTokenPoller(grant, attempt.csr, check)
	config.PollToken = func(code string, _ int) (*nexus.TokenResponse, error) { return ccPollDeviceAuthTokenWith(code, poll) }
	config.Connect = func(token *nexus.TokenResponse, code string) error {
		// The UI admits this callback only after its current/expiry/cancel fence.
		if token == nil || token.Authkey == "" || code != grant || connect == nil {
			return errors.New("current device authorization is missing")
		}
		accepted := *token
		return connect(&accepted, code, attempt)
	}
	return config, nil
}

func ccStartDeviceAuthFlowWith(start func() (*nexus.DeviceCodeResponse, error), now func() time.Time) (*controlcenter.DeviceAuthConfig, error) {
	if start == nil || now == nil {
		return nil, errors.New("device authorization is unavailable")
	}
	// Anchor the original grant deadline before the request, not when a slow
	// response arrives or when a later token response supplies its own expiry.
	startedAt := now()
	resp, err := start()
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.ExpiresIn <= 0 || int64(resp.ExpiresIn) > int64(time.Duration(1<<63-1)/time.Second) {
		return nil, errors.New("invalid device authorization expiry")
	}

	return &controlcenter.DeviceAuthConfig{
		UserCode:        resp.UserCode,
		VerificationURI: resp.VerificationURI,
		DeviceCode:      resp.DeviceCode,
		ExpiresIn:       resp.ExpiresIn,
		ExpiresAt:       startedAt.Add(time.Duration(resp.ExpiresIn) * time.Second),
		Interval:        resp.Interval,
	}, nil
}

// ccPollDeviceAuthToken only fetches a token. The UI rejects late results before
// admitting any local persistence or registration effects.
func ccPollDeviceAuthToken(deviceCode string, interval int) (*nexus.TokenResponse, error) {
	client := nexus.NewDeviceAuthClient(authServiceURL)
	return ccPollDeviceAuthTokenWith(deviceCode, client.CheckToken)
}

func ccPollDeviceAuthTokenWith(deviceCode string, check func(string) (*nexus.TokenResponse, error)) (*nexus.TokenResponse, error) {
	if check == nil {
		return nil, errors.New("device authorization polling is unavailable")
	}
	// Use checkToken for single poll (not blocking PollForToken)
	token, err := check(deviceCode)
	if err != nil {
		return nil, ccTokenPollError(deviceCode, err)
	}
	ccTokenServerErrors.Delete(deviceCode)
	if token == nil || token.Authkey == "" {
		return nil, &nexus.TokenError{ErrorCode: "authorization_pending"}
	}
	clonedToken := *token
	return &clonedToken, nil
}

// ccTokenServerErrors counts consecutive 5xx token answers per device code.
var ccTokenServerErrors sync.Map

// ccEndDeviceAuthFlow runs after the modal's synchronous poll has returned, so no late
// answer can recreate a retry entry after cleanup.
func ccEndDeviceAuthFlow(deviceCode string) {
	ccTokenServerErrors.Delete(deviceCode)
}

// ccTokenPollError keeps the Control Center modal polling through a bounded run
// of 5xx answers (the modal only continues on typed retry answers), matching the
// CLI's nexus.PollForTokenWithCSR. Any other error, or too many 5xx in a row,
// is returned unchanged and ends the modal.
func ccTokenPollError(deviceCode string, err error) error {
	var serverErr *nexus.TokenServerError
	if !errors.As(err, &serverErr) {
		ccTokenServerErrors.Delete(deviceCode)
		return err
	}
	n := 1
	if v, ok := ccTokenServerErrors.Load(deviceCode); ok {
		n = v.(int) + 1
	}
	if n > nexus.MaxConsecutiveTokenServerErrors {
		ccTokenServerErrors.Delete(deviceCode)
		return err
	}
	ccTokenServerErrors.Store(deviceCode, n)
	return &nexus.TokenError{ErrorCode: "authorization_pending", ErrorDescription: fmt.Sprintf("server error %d, retrying", serverErr.StatusCode)}
}

// ccConnectWithDeviceToken persists, registers and links the exact response
// admitted by the modal's original-deadline/cancellation fence. An admitted
// synchronous operation is not rolled back if cancellation arrives later.
// Saved device credentials alone do not establish a completed device binding.
func ccConnectWithDeviceToken(token *nexus.TokenResponse, deviceCode string) error {
	return ccAcceptDeviceTokenWith(token, deviceCode, saveDeviceConfigToFile, ccRegisterDeviceToken)
}

func ccAcceptDeviceTokenWith(token *nexus.TokenResponse, deviceCode string, save func(*nexus.TokenResponse) error, connect func(*nexus.TokenResponse, string) error) error {
	if token == nil || token.Authkey == "" || deviceCode == "" || save == nil || connect == nil {
		return deviceEnrollmentRecoveryError(errors.New("current device authorization is missing"))
	}
	accepted := *token
	if accepted.DeviceAPIToken != "" || accepted.UserEmail != "" {
		persisted := accepted
		if err := save(&persisted); err != nil {
			// Preserve the existing nonfatal persistence policy: registration
			// still has this exact current response, including its authkey.
			Debug("failed to save device config: %v", err)
		}
	}
	return connect(&accepted, deviceCode)
}

func ccRegisterDeviceToken(token *nexus.TokenResponse, deviceCode string) error {
	return ccRegisterDeviceTokenAs(token, deviceCode, nil)
}

func ccRegisterDeviceTokenAs(token *nexus.TokenResponse, deviceCode string, attempt *deviceAuthIdentityAttempt) error {
	// Get node name from manifest or hostname
	nodeName := ""
	if manifest, _, err := findAndReadManifest(); err == nil && manifest != nil {
		nodeName = manifest.Node.Name
	}
	if nodeName == "" {
		nodeName, _ = os.Hostname()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	config := network.ServerConfig{
		Hostname:   deviceEnrollmentHostname(nil, nodeName),
		ControlURL: nexusURL,
		AuthKey:    token.Authkey,
	}

	err := ccConnectDeviceEnrollmentWithIdentity(token, deviceCode, attempt, func() error {
		_, err := network.Connect(ctx, config)
		return err
	}, completeDeviceEnrollment, network.Disconnect)
	if err != nil {
		return err
	}
	if trustErr := persistPrivateCATrust(authServiceURL, nexusURL); trustErr != nil {
		_ = network.Disconnect()
		return trustErr
	}
	// Persist the control URL enrolled against (citadel-cli#1110) so later
	// reconnects target this control plane, not the compiled-in default.
	persistNexusURLBestEffort(nexusURL)
	return nil
}

// ccDisconnect disconnects from the network
func ccDisconnect() error {
	return network.Logout()
}

// ccWorkerIsRunning returns true if the worker is running
func ccWorkerIsRunning() bool {
	ccWorkerMu.Lock()
	defer ccWorkerMu.Unlock()
	return ccWorkerRunning
}

// ccWorkerOwnsConsumption backs controlcenter.WorkerCallbacks.OwnsConsumption
// (issue #658): true only while this process's own runTUIWorker call is the
// node's job consumer, false in monitor-only mode (a dedicated `citadel work`
// holds the worklock) or before/after the worker's consume loop runs.
func ccWorkerOwnsConsumption() bool {
	ccWorkerMu.Lock()
	defer ccWorkerMu.Unlock()
	return ccWorkerConsuming
}

// ccStartWorker starts the worker in the background
func ccStartWorker(activityFn func(level, msg string)) error {
	ccWorkerMu.Lock()
	if ccWorkerRunning {
		ccWorkerMu.Unlock()
		return fmt.Errorf("worker is already running")
	}
	ccActivityFn = activityFn
	ccWorkerMu.Unlock()

	// Create a cancellable context for the worker
	ctx, cancel := context.WithCancel(context.Background())

	ccWorkerMu.Lock()
	ccWorkerCancel = cancel
	ccWorkerMu.Unlock()

	// Start worker in goroutine
	go func() {
		defer func() {
			resetControlCenterWorkerDetail()
			ccWorkerMu.Lock()
			ccWorkerRunning = false
			ccWorkerConsuming = false
			ccWorkerQueue = ""
			ccWorkerMu.Unlock()
		}()

		if err := runTUIWorker(ctx, activityFn); err != nil {
			if err != context.Canceled && activityFn != nil {
				activityFn("error", fmt.Sprintf("Worker error: %v", err))
			}
		}
	}()

	ccWorkerMu.Lock()
	ccWorkerRunning = true
	ccWorkerMu.Unlock()

	return nil
}

// ccStopWorker stops the running worker
func ccStopWorker() error {
	ccWorkerMu.Lock()
	defer ccWorkerMu.Unlock()

	if !ccWorkerRunning {
		return fmt.Errorf("worker is not running")
	}

	if ccWorkerCancel != nil {
		ccWorkerCancel()
		ccWorkerCancel = nil
	}

	return nil
}

// acquireControlCenterWorkerLock takes the same worker lock as `citadel work`.
// Contention means monitor-only mode; other errors cannot safely establish an
// owner and therefore fail closed instead of starting a second consumer.
func acquireControlCenterWorkerLock(stateDir string, logf func(string, ...any)) (*worklock.Lock, bool, int, error) {
	lock, err := worklock.Acquire(stateDir, Version, logf)
	if err == nil {
		return lock, false, 0, nil
	}
	var running *worklock.ErrAlreadyRunning
	if errors.As(err, &running) {
		return nil, true, running.PID, nil
	}
	return nil, false, 0, fmt.Errorf("cannot acquire worker ownership: %w", err)
}

// controlCenterJobRecordFn records a completed job into the control-center
// worker's usage store, stamping the serving node id runWork publishes. A nil
// store leaves records unrecorded; a failed insert is reported but never
// interrupts job consumption. This replaces the old callback that discarded
// every record (citadel-cli#1645).
func controlCenterJobRecordFn(store *usage.Store, nodeName string, warn func(string)) func(usage.UsageRecord) {
	return func(record usage.UsageRecord) {
		if store == nil {
			return
		}
		record.NodeID = nodeName
		if err := store.Insert(record); err != nil && warn != nil {
			warn(fmt.Sprintf("usage insert error: %v", err))
		}
	}
}

// runTUIWorker runs the worker for the TUI (simplified version of runWork)
func runTUIWorker(ctx context.Context, activityFn func(level, msg string)) error {
	activity := func(level, msg string) {
		if activityFn != nil {
			activityFn(level, msg)
		}
	}

	// Mirrors runWork's boot-time --node-dir refusal. APPLY_DEVICE_CONFIG now
	// receives the resolved node directory, but module reconciliation still
	// writes both the redirected manifest and the invoker-scoped module lockfile.
	// Refuse the split state until that separate subsystem is override-aware.
	if override := resolveNodeDirOverride(); override != "" {
		return fmt.Errorf(
			"--node-dir/CITADEL_NODE_DIR (%q) is not supported by the control center's worker mode: "+
				"module reconciliation would split the redirected node manifest from the invoker-scoped "+
				"module lockfile. Unset the override to use the control center, or use "+
				"'citadel module stop|start|restart' for targeted node operations.",
			override)
	}

	// Acquire the same single-instance lock as `citadel work`. If a dedicated
	// worker already holds it (issues #443/#435/#455), the control center
	// MUST NOT compete for this node's jobs: two consumers in the same consumer
	// group split the per-node stream non-deterministically, so node-targeted
	// privileged jobs (WHATSAPP_PROVISION, AGENT_UPDATE) were randomly grabbed by
	// the control-center worker and failed with "no handler" even though the real
	// worker's binary handles them (the competing-consumer incident). When a worker
	// is present this worker branch becomes a read-only shared-status monitor;
	// the real worker owns consumption, collection and publishing.
	//
	// Hold this lease through runner and updater shutdown, so a later work
	// invocation cannot become a second consumer, automatic installer, or
	// reservation reconciler while a fine-tune job is active here.
	ccWorkerLock, workerHeld, workerPID, err := acquireControlCenterWorkerLock(network.GetStateDir(),
		func(format string, args ...any) { activity("info", fmt.Sprintf(format, args...)) })
	if err != nil {
		return err
	}
	if ccWorkerLock != nil {
		defer ccWorkerLock.Release() // early construction failures also free it
	}
	if workerHeld {
		activity("info", fmt.Sprintf("Dedicated worker detected (PID %d); control center runs in monitor-only mode (no job consumption)", workerPID))
	}
	// Feeds ccWorkerOwnsConsumption / controlcenter.WorkerCallbacks.OwnsConsumption
	// (issue #658): this process only ever reaches its own consume loop below
	// when it owns the lock, so that's also the right moment to record it as the
	// node's job-consuming worker for the detach-on-quit decision.
	ccWorkerMu.Lock()
	ccWorkerConsuming = ccWorkerLock != nil
	ccWorkerMu.Unlock()
	if workerHeld {
		// The existing owner supplies worker observations. This branch must stay
		// before clock, device/API source, collector and publisher construction:
		// the monitor owns no queue, heartbeat, enrollment or replacement worker.
		activity("info", "Reading dedicated worker status over the shared local control surface")
		return runControlCenterWorkerMonitor(ctx, network.GetStateDir(), workerPID, network.SessionControlWorkerDetailRequest)
	}

	clockMonitor, stopClockMonitor := startClockMonitor(ctx)
	defer stopClockMonitor()
	// Construction-time gates use this immutable snapshot. Heartbeats compare
	// it with current persisted intent so restart-bound changes remain pending
	// until a new worker confirms them after startup.
	stopPermissionExpiryMonitor := startPermissionExpiryMonitor(ctx, nodePermissionsDir())
	defer stopPermissionExpiryMonitor()
	ccAppliedPermissions := loadNodePermissions()
	deviceConfig := getDeviceConfigFromFile()
	// ccWorkerState carries this worker's platform-health observations to the
	// mesh healer's recovery gate. Without it the control-center worker would
	// write no session marker and `citadel status` would always say unknown.
	ccWorkerState := worker.NewWorkerState()
	role, err := resolveWorkerRole(deviceConfig, "")
	if err != nil {
		return err
	}
	// The TUI starts this worker from ccOnNetworkConnect after a successful
	// connect. Refuse a control source if that connection has since gone away.
	controlNodeID, err := controlCenterWorkerIdentity(ctx, role, deviceConfig, network.IsGlobalConnected, controlWorkerIdentity)
	if err != nil {
		return err
	}
	activity("info", fmt.Sprintf("Worker role: %s (startup policy; changes require restart)", role))

	// Heartbeat auto_update telemetry (citadel-cli#1134), the control-center's
	// worker-owned startup path. Mirrors runWork: a cache created before the
	// publisher starts, seeded once ("unavailable"), reconciled against the
	// running version, and flipped to "periodic" by the updater's refresh only
	// when this process owns the worker lock (ccWorkerLock != nil).
	ccAutoUpdateReport := &update.ReportCache{}
	ccAutoUpdateReportFn := func() *status.AutoUpdateReport {
		return autoUpdateReportFrom(ccAutoUpdateReport.Load())
	}
	_ = update.ReconcilePendingOnStartup(time.Now(), Version)
	ccAutoUpdateReport.Store(buildAutoUpdateSnapshot(autoUpdatePolicyInputs{}, "unavailable", update.InspectSelfUpdateCapability()))

	// Determine job source mode
	var source worker.JobSource
	var streamFactory func(job *worker.Job) worker.StreamWriter
	var queueReporter *apiWorkerQueueReporter

	// inferenceQueueReconciler mirrors cmd/work.go's #612/#824 wiring
	// (citadel-cli #823): watches for a serving-engine transition and
	// self-subscribes the inference queue the moment one appears, so a node
	// run via the Control Center does not need a restart to serve inference
	// started after boot. Registered as an OnStatus observer once the
	// heartbeat publisher exists, below. Stays nil unless the boot-time queue
	// set actually has a gap for it to fill (see missingQueues below) or a
	// dedicated `citadel work` holds this node's lock (workerHeld) -- in that
	// case this TUI instance never runs a consume loop at all (see the
	// workerHeld early-return further down), so subscribing here would be
	// pure waste, not a fix.
	var inferenceQueueReconciler *worker.InferenceQueueReconciler

	if deviceConfig != nil && deviceConfig.DeviceAPIToken != "" {
		// API mode
		apiBaseURL := deviceConfig.APIBaseURL
		if apiBaseURL == "" {
			apiBaseURL = authServiceURL
		}

		// Boot-time queue resolution (cpu-general base + FetchWorkerConfig
		// workQueue + org shellQueue + inference queues), shared with runWork
		// (cmd/work.go) via resolveWorkerQueues (citadel-cli#839) so the two
		// entry points cannot drift apart on which queues an equivalent node
		// ends up consuming. Before this fix the TUI worker path built its own
		// inline set (resolveControlCenterInferenceQueues) that covered the
		// cpu-general base and inference queues (#612/#823/#837) but never
		// fetched the platform-assigned workQueue or joined the org shell
		// queue, so a TUI-run node silently missed jobs dispatched to either.
		//
		// ccNodeCaps/ccServing are only computed when !workerHeld (skip the
		// manifest read / docker ps when the resolver will Skip anyway --
		// resolveWorkerQueues never touches them in that case, see its doc
		// comment for why: a dedicated `citadel work` already owns this
		// node's consumption and the Control Center must not compete for it).
		var ccNodeCaps *capabilities.NodeCapabilities
		ccServing := false
		if !workerHeld && role != config.WorkerRoleControl {
			if manifest, _, mErr := findAndReadManifest(); mErr == nil && manifest != nil && manifest.Capabilities != nil {
				ccNodeCaps = manifestToNodeCapabilities(manifest.Capabilities)
			} else {
				ccNodeCaps = capabilities.DetectNodeCapabilities()
			}
			ccServing = nodeIsServingModels(ctx)
		}
		// Deliberately does NOT write the resolved OrgID back onto
		// deviceConfig.OrgID: unlike runWork, the pre-#839 Control Center
		// path never called FetchWorkerConfig at all, so downstream org
		// resolution here (perNodeOrgID below, the heartbeat orgID further
		// down) still falls back to manifest.Node.OrgID exactly as before.
		// Propagating the fetched org would let it silently outrank that
		// existing fallback -- a behavior change outside #839's scope
		// (queue-set parity only). See resolveWorkerQueues' doc comment.
		ccQueueResult := resolveWorkerQueues(ctx, workerQueueParams{
			Role:       role,
			NodeID:     controlNodeID,
			APIBaseURL: apiBaseURL,
			Token:      deviceConfig.DeviceAPIToken,
			OrgID:      deviceConfig.OrgID,
			NodeCaps:   ccNodeCaps,
			Serving:    ccServing,
			WorkerHeld: workerHeld,
			DebugFn:    func(format string, args ...any) { activity("info", fmt.Sprintf(format, args...)) },
		})
		if ccQueueResult.Err != nil {
			return ccQueueResult.Err
		}
		ccQueueNames, ccMissingQueues := ccQueueResult.Queues, ccQueueResult.Missing

		apiSource := worker.NewAPISource(worker.APISourceConfig{
			PinnedQueue:      controlPinnedQueue(role, ccQueueNames),
			BaseURL:          apiBaseURL,
			Token:            deviceConfig.DeviceAPIToken,
			QueueNames:       ccQueueNames,
			ConsumerGroup:    "",
			BlockMs:          5000,
			MaxAttempts:      3,
			LogFn:            activity, // Route logs through TUI
			PlatformObserver: ccWorkerState.ObservePlatform,
		})

		if err := apiSource.Connect(ctx); err != nil {
			return fmt.Errorf("failed to connect to Redis API: %w", err)
		}
		queueReporter = &apiWorkerQueueReporter{
			source: apiSource, dir: network.GetNodeConfigDir(), pid: os.Getpid(),
			onError: func(err error) { activity("warning", fmt.Sprintf("worker queue snapshot unavailable: %v", err)) },
		}
		queueReporter.Refresh()

		if desired := desiredWorkerInferenceQueues(ccNodeCaps, ccQueueResult.WorkQueue); !workerHeld && role != config.WorkerRoleControl && len(desired) > 0 {
			inferenceQueueReconciler = worker.NewInferenceQueueReconciler(
				desired,
				nodeIsServingModels,
				func(_ context.Context, queue string) error {
					queueReporter.AddQueue(queue) // APISource creates its consumer group lazily
					return nil
				},
			)
			inferenceQueueReconciler.SetSubscribed(ccServing && len(ccMissingQueues) == 0)
			inferenceQueueReconciler.RemoveQueue = func(_ context.Context, queue string) error {
				return queueReporter.RemoveQueue(queue)
			}
		}

		// Enable WebSocket for real-time pub/sub. Same defect and same fix as
		// the worker path (issue #723): one failed connect used to disable
		// real-time pub/sub for the life of the process. Retries in the
		// background with backoff/jitter, honoring any 429 retry_after.
		enableWebSocketWithRetry(ctx, wsConnector{client: apiSource.Client()},
			func(level, format string, args ...any) {
				activity(level, fmt.Sprintf(format, args...))
			})

		source = apiSource
		streamFactory = worker.CreateAPIStreamWriterFactory(ctx, apiSource)

		activity("info", "Worker mode: API (secure)")

		ccWorkerMu.Lock()
		ccWorkerQueue = "api"
		ccWorkerMu.Unlock()
	} else {
		// No device_api_token configured - worker can't start
		// Note: Direct Redis mode is only available via 'citadel work' command
		return fmt.Errorf("no API token configured (complete device authorization first)")
	}

	// Record and self-heal this worker's control/map session, exactly as
	// runWork does. This branch owns the single-instance lock (the monitor-only
	// branch returned above), so no other process is re-dialing this node.
	meshHealer := startMeshHealer(ctx, deviceConfig, ccWorkerState, true, ccWorkerLock != nil)
	defer meshHealer.Stop()

	// Get node name and Headscale node ID
	nodeName := ""
	headscaleNodeID := controlNodeID
	if netStatus, err := network.GetGlobalStatus(ctx); err == nil && netStatus.Connected && netStatus.Hostname != "" {
		nodeName = netStatus.Hostname
		headscaleNodeID = netStatus.NodeID
	} else {
		nodeName, _ = os.Hostname()
	}

	// Publish this worker's serving identity on every stream event, exactly as
	// runWork does. The platform verifier records the serving node id from these
	// events (and the heartbeat/usage records below); receipts sign the same
	// value (citadel-cli#1638/#1641/#1645). Without this a control-center-only
	// node's jobs reach the verifier with no serving node id and cannot verify.
	if apiSource, ok := source.(*worker.APISource); ok && apiSource.Client() != nil {
		apiSource.Client().SetNodeMeta(nodeName, nodeName)
		activity("info", fmt.Sprintf("node meta set: node_id=%s, node_name=%s", nodeName, nodeName))
	}

	// Subscribe to this node's per-node shell stream so node-targeted MCP jobs
	// (terminal_exec, code_*, file reads, node attachments) reach ONLY this node
	// instead of being claimed by a greedy peer on the shared shell stream
	// (issue #3914). The canonical `citadel` (TUI) path must do this too, not
	// just `citadel work` -- otherwise node-targeted jobs are never consumed in
	// the normal run mode. Mirrors the subscription in runWork(); purely additive
	// (the shared shell stream is still consumed for untargeted work).
	if headscaleNodeID == "" {
		if id := network.GetGlobalNodeID(ctx); id != "" {
			headscaleNodeID = id
		}
	}
	// Only subscribe to the per-node stream when NO dedicated worker holds the lock.
	if role == config.WorkerRoleControl && headscaleNodeID != controlNodeID {
		_ = source.Close()
		return fmt.Errorf("control worker identity changed during startup; restart to select the current per-node stream")
	}
	// If a worker is present it owns the per-node stream; a second subscriber here
	// would re-introduce the competing-consumer split.
	if workerHeld {
		activity("info", "Per-node stream owned by the dedicated worker; control center does not subscribe")
	} else if headscaleNodeID != "" {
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
			if queueReporter != nil {
				queueReporter.AddQueue(perNodeQueue)
			}
			activity("info", fmt.Sprintf("Per-node shell stream: %s", perNodeQueue))
		} else {
			activity("warning", "Per-node shell stream skipped (org id unknown); node-targeted jobs fall back to the shared stream")
		}
	} else {
		activity("warning", "Per-node shell stream skipped (node ID unavailable); node-targeted jobs fall back to the shared stream")
	}

	// The control-center heartbeat starts before entering runner.Run, but must
	// not publish until the full handler set (including privileged handlers) is
	// installed. The collector reads through this pointer on every heartbeat.
	var ccNodeRunner atomic.Pointer[worker.Runner]
	var startHeartbeatPublisher func()

	// Create status collector for heartbeat
	collector := status.NewCollector(status.CollectorConfig{
		Role:                role.Report(),
		ClockState:          clockMonitor,
		NodeName:            nodeName,
		ConfigDir:           "",
		Services:            nil,
		PermissionsProvider: loadNodePermissions,
		CobrowseJobRecovery: func() bool {
			runner := ccNodeRunner.Load()
			return runner != nil && runner.CobrowseJobRecoveryAvailable()
		},
		JobTypes: func() []string {
			runner := ccNodeRunner.Load()
			if runner == nil {
				return nil
			}
			return runner.SupportedJobTypes()
		},
	})

	// Start heartbeat publisher if we have API mode
	if deviceConfig != nil && deviceConfig.DeviceAPIToken != "" {
		orgID := ""
		if deviceConfig.OrgID != "" {
			orgID = deviceConfig.OrgID
		} else if manifest, _, err := findAndReadManifest(); err == nil {
			orgID = manifest.Node.OrgID
		}

		if orgID != "" {
			if apiSource, ok := source.(*worker.APISource); ok {
				// Wire anonymous activity telemetry through the same
				// authenticated Redis API client the heartbeat uses. Gated
				// at emit time by the anon_telemetry_enabled flag; payloads
				// carry only node/debug context, never user PII.
				telemetry.Configure(
					apiSource.Client(),
					platform.ConfigDir(),
					nodeName,
					headscaleNodeID,
					orgID,
					Version,
				)

				// Periodically report the node's ActualState (installed-module
				// set + per-module health) to the control plane (#353,
				// report-only v1). Same device-authed client, same opt-out gate
				// as activity telemetry; node_id is the canonical Headscale ID so
				// the server can re-derive org and ignore any payload org claim.
				if emitter := nodestate.New(nodestate.Config{
					Poster:    apiSource.Client(),
					Inspector: newCIAwareInspector(nodestate.DockerInspector()),
					ConfigDir: platform.ConfigDir(),
					NodeID:    headscaleNodeID,
					Version:   Version,
				}); emitter != nil {
					go emitter.Run(ctx)
					activity("info", "Node-state reporting started")
				}

				// Only the control center publishes heartbeat when NO dedicated
				// worker owns this node. A `citadel work` daemon holding the lock
				// already publishes heartbeat for this nodeId (see runWork); a
				// second publisher here would double the control-plane heartbeat
				// volume (the 429 self-DoS class the worklock work targeted) and
				// flap node status between two competing publishers. The monitor-only
				// gate below stops job consumption but not heartbeat publishing, so
				// gating the publisher start here is what closes #571 (Phase 0).
				// When skipped, the heartbeat indicator (ccHeartbeatFn) is left unset
				// so the TUI never falsely claims "Heartbeat publishing started".
				if workerHeld {
					activity("info", fmt.Sprintf("Dedicated worker holds this node (PID %d); control center will NOT publish a second heartbeat (monitor-only)", workerPID))
				} else if apiPublisher, err := heartbeat.NewAPIPublisher(
					controlCenterAPIPublisherConfig(apiSource.Client(), nodeName, headscaleNodeID, orgID, activity),
					collector,
				); err == nil {
					// Include current permissions in heartbeat
					apiPublisher.SetPermissionsProvider(func() *heartbeat.PermissionState {
						return currentPermissionsForHeartbeat(ccAppliedPermissions)
					})

					if inferenceQueueReconciler != nil {
						inferenceQueueReconciler.Log = func(format string, args ...any) {
							activity("info", fmt.Sprintf(format, args...))
						}
						// Same shape as runWork's registration (cmd/work.go): ignore
						// the passed-in NodeStatus and re-check serving via
						// nodeIsServingModels (DiscoverLocalEngines) so this reconciler
						// agrees with the startup check it mirrors, and dispatch via
						// `go` because nodeIsServingModels's underlying docker ps has
						// no context deadline -- running it inline here would stall
						// every subsequent heartbeat publish on a wedged runtime. The
						// reconciler self-limits to one in-flight probe.
						apiPublisher.SetOnStatus(func(_ *status.NodeStatus) { go inferenceQueueReconciler.Reconcile(ctx) })
					}

					// Fabric Pulse stats collector (citadel-cli#587), same wiring
					// as runWork: cached GPU + inference internals attached to
					// the heartbeat as the optional "stats" block. Started only
					// when this control center is the node's heartbeat publisher
					// (workerHeld is false here), so a node never runs two
					// collectors. CITADEL_HEARTBEAT_STATS=false is the kill
					// switch.
					if !pulse.Disabled() {
						pulseStats := pulse.NewCollector(pulse.CollectorConfig{
							Interval: pulse.ResolveInterval(""),
						})
						go pulseStats.Run(ctx)
						apiPublisher.SetStatsProvider(pulseStats.Latest)
					}
					apiPublisher.SetAutoUpdateProvider(ccAutoUpdateReportFn)
					startHeartbeatPublisher = func() {
						go func() {
							activity("info", "Heartbeat publishing started")

							// Update TUI heartbeat indicator periodically
							heartbeatTicker := time.NewTicker(30 * time.Second)
							defer heartbeatTicker.Stop()

							go func() {
								// Initial heartbeat indicator
								if ccHeartbeatFn != nil {
									ccHeartbeatFn(true)
								}
								for {
									select {
									case <-ctx.Done():
										return
									case <-heartbeatTicker.C:
										if ccHeartbeatFn != nil {
											ccHeartbeatFn(true)
										}
									}
								}
							}()

							if err := apiPublisher.Start(ctx); err != nil && err != context.Canceled {
								activity("warning", fmt.Sprintf("Heartbeat error: %v", err))
							}
						}()
					}
				}
			}
		}
	}

	// This control center holds the worker lock, so it
	// must handle the FULL node-job set (legacy + workflow + AGENT_UPDATE +
	// WHATSAPP_PROVISION), not a subset. Build handlers via the shared helper so the
	// registered set matches `citadel work` exactly and WHATSAPP_PROVISION /
	// AGENT_UPDATE never fail with "no handler" in a control-center-only run.

	// Pairing-display manager (citadel #659 P0), mirroring runWork's wiring:
	// this process holds the worker lock (or we returned above), so it is the
	// right place to reconcile any
	// stale code left by a previous crashed process before job consumption
	// starts, and to clear on graceful shutdown. Safe/idempotent to Configure
	// again even if a dedicated `citadel work` also configured its own
	// process's singleton at some point -- they are separate processes with
	// separate in-memory managers, coordinated only through the shared
	// on-disk crash marker.
	pairingdisplay.Configure(network.GetNodeConfigDir())
	if pairingdisplay.Get().ReconcileStale() {
		activity("info", "cleared a stale pairing-code display left by a previous process")
	}
	defer pairingdisplay.Get().Shutdown()

	// Create worker ID
	workerID := fmt.Sprintf("citadel-tui-%s", uuid.New().String()[:8])

	// Create handlers with activity callback to route job output through TUI.
	wsDir := resolveWorkspaceDir()
	ccPerms := ccAppliedPermissions

	// Workflow executor for WORKFLOW_RUN jobs, mirroring runWork's wiring.
	ccWfExec := workflow.NewExecutor(workflow.ExecutorConfig{
		HTTP: workflowHTTPPolicy(network.GetNodeConfigDir()),
		LLM:  workflowLLMPolicy(network.GetNodeConfigDir()),
		Shell: workflow.ShellConfig{
			WorkspaceDir: wsDir,
			// The SAME live shell gate SHELL_COMMAND uses (citadel-cli#1305): a
			// graph with a Shell node needs the `shell` permission + node passcode.
			Gate: jobs.ShellGate{Enabled: nodeShellEnabled, HasPasscode: nodeHasPasscode, VerifyPasscode: nodePasscodeVerifier, State: nodePasscodeState, Throttle: nodePasscodeThrottle},
		},
	})

	_, ccConfigDir, _ := findAndReadManifest()
	var ccPinnedServices []string
	if m, _, err := findAndReadManifest(); err == nil {
		ccPinnedServices = manifestPinnedServices(m)
	}
	// Captured once so the HANDLER-signed path (FILE_INDEX/embedding) and the
	// RUNNER-signed path (LLM_INFERENCE, citadel-cli#1287) share one convergent
	// signer — the same as runWork.
	ccWorkReceiptSigner := nodeidentity.Convergent(network.GetNodeConfigDir())
	ccWorkReceiptNodeID := servingReceiptNodeID(nodeName)
	nodeJobOpts := nodeJobHandlerOpts{
		Source:         source,
		OrgID:          nodeJobOrgID(),
		NodeID:         headscaleNodeID,
		LogFn:          activity,
		WorkspaceDir:   wsDir,
		ConfigDir:      ccConfigDir,
		PermissionsDir: nodePermissionsDir(),
		BindTickets:    &laneop.BindTickets{},
		IndexesDir:     jobs.IndexesDirFor(network.GetNodeConfigDir()),
		// The control-center worker is also a dispatched-work path, so it signs
		// FILE_INDEX/embedding receipts fail-closed too (aceteam#10876 C7), via the
		// same convergent node identity as runWork.
		WorkReceiptSigner:         ccWorkReceiptSigner,
		WorkReceiptNodeID:         ccWorkReceiptNodeID,
		ReceiptRoutingNodeID:      nodeName,
		AllowReadOutsideWorkspace: resolveAllowReadOutsideWorkspace(),
		AuthorizedRoots:           authorizedRootsResolver(),
		ShellDisabled:             !ccPerms.Shell,
		ShellEnabled:              nodeShellEnabled,
		ShellHasPasscode:          nodeHasPasscode,
		ShellVerifyPasscode:       nodePasscodeVerifier,
		DesktopDisabled:           !ccPerms.Desktop,
		DesktopEnabled:            nodeDesktopEnabled,
		BrowserEnabled:            nodeBrowserEnabled,
		SetupPostureEnabled:       func() bool { return setupPostureHolds(nodePermissionsDir()) },
		DesktopPasscodeState:      nodePasscodeState,
		ShellPasscodeState:        nodePasscodeState,
		PasscodeThrottle:          nodePasscodeThrottle,
		FilesDisabled:             !ccPerms.Files,
		FilesEnabled:              nodeFilesEnabled,
		WorkflowExec:              ccWfExec,
		HandlerLog:                func(format string, args ...any) { activity("info", fmt.Sprintf(format, args...)) },
		PinnedServices:            ccPinnedServices,
		InstanceEnabled:           instanceProvisioningEnabled(ccConfigDir),
	}
	// Swap manager (if any) is discarded here: this collector does not wire
	// WorkerLiveness/PinnedServices/ModelHotswap either (a pre-existing gap —
	// see CLAUDE.md's Service Preemption section), so surfacing swap activity
	// on the control-center-only heartbeat is a documented follow-up, not
	// silently regressed by this change.
	//
	// Cache index (citadel #682 P2a, aceteam-ai/citadel-cli#2229): the
	// control-center worker records MODEL_CACHE_PULL results and resolves
	// repo-id SERVICE_STARTs through the same store `citadel work` opens, so a
	// catalog llamacpp deploy resolves the same file here as there. The store
	// is opened per worker run, after the worker lock above and before the node
	// job handlers are built. That lock is the same worklock `citadel work`
	// takes, so the two processes never hold writable stores on the file at
	// once; the monitor-only branch returned above, so it never opens it.
	jobs.InitCacheIndexStore(filepath.Join(network.GetNodeConfigDir(), cacheindex.FileName),
		func(format string, args ...any) { activity("info", fmt.Sprintf(format, args...)) })
	// Drop the store in the auto-updater's afterCancel hook, which
	// runWorkerWithAutoUpdater runs BEFORE it releases the worker lock (that
	// release is deferred first, and the hook fires in the later deferred
	// closure). A plain deferred reset in this function would instead run only
	// after runWorkerWithAutoUpdater returned -- i.e. after the lock was already
	// released -- letting another worker open and write the file while this
	// process still held a stale in-memory snapshot.
	//
	// The source-order test cannot catch that mistake; the lifecycle test
	// pins that afterCancel runs while the lock is still held.
	handlers, _ := buildNodeJobHandlers(nodeJobOpts)
	startNodeLaneBindSocket(ctx, nodeJobOpts)

	// Record and publish usage for jobs this worker runs. runWork does the same
	// (cmd/work.go); the control center used to discard every UsageRecord, so a
	// control-center-only node sent no serving node id or signed receipt bodies
	// to the verifier (citadel-cli#1645). Best-effort: a missing node dir or
	// store must never stop job consumption.
	var ccUsageStore *usage.Store
	if nodeDir, err := platform.DefaultNodeDir(""); err != nil {
		activity("warning", fmt.Sprintf("usage tracking disabled (no node dir): %v", err))
	} else {
		var publishFn usage.PublishFunc
		if apiSource, ok := source.(*worker.APISource); ok && apiSource != nil {
			publishFn = createUsagePublishFn(true, apiSource, "", "")
		}
		// The syncer runs on a child context; Close stops it and waits for its
		// final drain before closing the store (citadel-cli#2130).
		tracking, err := openControlCenterUsage(ctx, filepath.Join(nodeDir, "usage.db"), publishFn, func(level, msg string) { activity(level, msg) })
		if err != nil {
			activity("warning", fmt.Sprintf("usage tracking disabled: %v", err))
		} else {
			ccUsageStore = tracking.store
			defer tracking.Close()
		}
	}

	// Create runner with TUI callbacks
	runner := worker.NewRunner(source, handlers, worker.RunnerConfig{
		ClockState:   clockMonitor,
		WorkerID:     workerID,
		NodeID:       headscaleNodeID,
		AgentVersion: Version,
		Verbose:      false,
		ActivityFn:   activity, // Route logs through TUI
		JobRecordFn: controlCenterJobRecordFn(ccUsageStore, nodeName, func(msg string) {
			activity("warning", msg)
		}),
		// RUNNER-signed dispatched work (LLM_INFERENCE, citadel-cli#1287) signs with
		// the same convergent identity the handler-signed path uses above.
		WorkReceiptSigner: ccWorkReceiptSigner,
		WorkReceiptNodeID: ccWorkReceiptNodeID,
	})

	if streamFactory != nil {
		runner.WithStreamWriterFactory(streamFactory)
	}

	// Register the node-targeted privileged handlers (AGENT_UPDATE, WHATSAPP_PROVISION)
	// on the live runner, shared with runWork. This closes the "no handler" hazard for
	// a control-center-only node.
	registerPrivilegedNodeJobHandlers(runner, nodeJobOpts)
	if ccWorkerLock != nil && deviceConfig != nil {
		defer startWorkerControl(ctx, source, deviceConfig.OrgID, nodeJobOpts)()
	}
	go runLocalFlowCleanupReconciler(ctx, liveLocalFlowDeps(), time.Minute, func(err error) {
		activity("error", fmt.Sprintf("local Flow container cleanup pending: %v", err))
	})
	startStatusPublisherAfterRunner(&ccNodeRunner, runner, startHeartbeatPublisher)
	activity("success", "Worker started, listening for jobs...")

	// Monitor-only mode returned above. The fully initialized runner supplies
	// drain/idle signals; its return also stops the updater before the lock is
	// released, even when no explicit stop cancelled the parent context.
	return runWorkerWithAutoUpdater(ctx, ccWorkerLock, autoUpdatePolicyInputs{}, runner,
		func(format string, args ...any) { activity("info", fmt.Sprintf(format, args...)) }, autoUpdateRuntime{
			refresh: func() {
				ccAutoUpdateReport.Store(buildAutoUpdateSnapshot(autoUpdatePolicyInputs{}, "periodic", update.InspectSelfUpdateCapability()))
			},
			// Runs before runWorkerWithAutoUpdater releases ccWorkerLock; see
			// the cache-index comment above buildNodeJobHandlers.
			afterCancel: jobs.ResetCacheIndexStore,
		})
}

// buildProxmoxConfig checks for saved Proxmox configuration or auto-detects
// a local Proxmox installation and returns a ProxmoxConfig for the TUI.
func buildProxmoxConfig() controlcenter.ProxmoxConfig {
	configDir := platform.ConfigDir()

	// Try saved configuration first
	if pmxCfg, err := pmx.LoadConfig(configDir); err == nil && pmxCfg != nil && pmxCfg.BaseURL != "" {
		return controlcenter.ProxmoxConfig{
			Enabled:  true,
			BaseURL:  pmxCfg.BaseURL,
			TokenID:  pmxCfg.TokenID,
			Secret:   pmxCfg.TokenSecret,
			NodeName: pmxCfg.NodeName,
		}
	}

	// Try auto-detection (checks /etc/pve and pvesh)
	if pveInfo, err := platform.DetectProxmox(); err == nil && pveInfo.IsInstalled {
		return controlcenter.ProxmoxConfig{
			Enabled:  true,
			BaseURL:  "https://localhost:8006",
			NodeName: pveInfo.NodeName,
		}
	}

	return controlcenter.ProxmoxConfig{}
}
