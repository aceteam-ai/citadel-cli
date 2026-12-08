package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
)

const integrationProbeInterval = 60 * time.Second

// workIntegrationMonitor owns the lazily-started integration monitor for this
// worker process. The monitor is only built once a declaration exists, so a
// node with no integrations pays neither a goroutine nor a heartbeat field. A
// provisioned bridge that appears later (or a rotated tenant key) is picked up
// because declarations are re-derived on every pass.
type workIntegrationMonitor struct {
	ctx context.Context
	mu  sync.Mutex
	m   *status.IntegrationMonitor
	wg  sync.WaitGroup
}

func newWorkIntegrationMonitor(ctx context.Context) *workIntegrationMonitor {
	return &workIntegrationMonitor{ctx: ctx}
}

// ensure starts the monitor on the first pass that sees a declaration. It is
// called from the heartbeat provider and from the gateway registry watcher, so
// it must be safe for concurrent use.
func (w *workIntegrationMonitor) ensure() *status.IntegrationMonitor {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m != nil {
		return w.m
	}
	if len(integrationDeclarations()) == 0 {
		return nil
	}
	m := status.NewIntegrationMonitor(status.IntegrationMonitorConfig{
		Declarations: integrationDeclarations,
		Interval:     integrationProbeInterval,
		Log:          func(format string, args ...any) { Log(format, args...) },
	})
	w.m = m
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		m.Run(w.ctx)
	}()
	return m
}

// wait blocks until the monitor goroutine (if one was started) has exited. It
// exists so tests can cancel the context and join the goroutine before cleaning
// up packages it reads through.
func (w *workIntegrationMonitor) wait() {
	w.wg.Wait()
}

// health is the status.Collector provider. It starts the monitor on first use
// and returns the latest block.
func (w *workIntegrationMonitor) health() []status.IntegrationHealth {
	m := w.ensure()
	if m == nil {
		return nil
	}
	return m.Snapshot()
}

// integrationDeclarations derives the probe targets from the provisioned-service
// registry and the bridge env on EVERY call. The registry holds the loopback
// port, while the env holds the per-tenant key and account id; re-reading both
// is what makes a later provision or key rotation visible without a restart.
//
// It resolves the services dir READ-ONLY (findAndReadManifest). The heartbeat
// Collect path calls this, so it must never enter the create-capable
// findOrCreateManifest path, take the node pointer lock, print, or write a file.
// When the services dir cannot be resolved there is nothing to declare.
func integrationDeclarations() []status.IntegrationDeclaration {
	servicesDir, err := servicesDirForNodeRead()
	if err != nil {
		return nil
	}
	entries, err := provisionedRegistry().List()
	if err != nil {
		return nil
	}
	env, err := whatsapp.LoadEnv(servicesDir)
	if err != nil {
		env = map[string]string{}
	}
	managed := whatsapp.IsDeployed(servicesDir)
	project := whatsapp.ProjectName(servicesDir)

	out := make([]status.IntegrationDeclaration, 0, len(entries))
	for _, e := range entries {
		switch e.Name {
		case whatsapp.ServiceName:
			if e.Port <= 0 {
				continue
			}
			// Never probe this node's own status/control/gateway listeners, even
			// if a bad registry entry points there.
			if err := validateModuleRoutePort(e.Port); err != nil {
				continue
			}
			d := status.IntegrationDeclaration{
				Integration:   "whatsapp",
				AccountRef:    whatsappAccountRef(env),
				BaseURL:       fmt.Sprintf("http://127.0.0.1:%d", e.Port),
				APIKey:        env["TENANT_API_KEY"],
				BridgeVersion: env["BRIDGE_VERSION"],
				Managed:       managed,
			}
			if managed {
				// Evaluated inside the monitor pass, not on the Collect path: an
				// operator stop means self-heal must not restart the bridge, but a
				// crash exit must be restarted.
				d.Runtime = func(ctx context.Context) status.IntegrationRuntimeState {
					return whatsappBridgeRuntime(ctx, project, servicesDir)
				}
				d.Restart = func(ctx context.Context) error {
					return whatsappRestartBridge(ctx, servicesDir)
				}
			}
			out = append(out, d)
		}
	}
	return out
}

// Seams for tests. Production uses the container runtime and the compose helper.
var (
	whatsappBridgeRuntime  = bridgeRuntimeState
	whatsappRestartBridge  = restartWhatsAppBridge
	observeBridgeContainer = observeBridgeContainerState
)

// bridgeContainerObservation is what the container runtime reports for the
// bridge service of a compose project.
type bridgeContainerObservation struct {
	// Exists is false when no container (running or stopped) is left for the
	// bridge service, as after `compose down`.
	Exists bool
	// State is the runtime's state string ("running", "exited", ...).
	State string
}

// bridgeRuntimeState decides the bridge's runtime state for the integration
// monitor. It owns the operator-stop versus crash distinction:
//
//   - an operator stop is the durable desired_status: stopped marker (the same
//     one `citadel module stop` writes and the boot paths honor via
//     serviceStartDisabled), or an explicit down, which removes the container;
//   - a crash is an exited or dead container with no such marker, whatever its
//     exit code, or a container still in created (a start that failed);
//   - a runtime-check error is unknown, never a stop.
//
// The check is bounded by the caller's ctx, so shutdown does not wait on it.
func bridgeRuntimeState(ctx context.Context, project, servicesDir string) status.IntegrationRuntimeState {
	if bridgeStoppedByOperator(servicesDir) {
		return status.IntegrationRuntimeStopped
	}
	obs, err := observeBridgeContainer(ctx, project)
	if err != nil {
		return status.IntegrationRuntimeUnknown
	}
	if !obs.Exists {
		return status.IntegrationRuntimeStopped
	}
	switch obs.State {
	case "running", "restarting":
		return status.IntegrationRuntimeRunning
	case "exited", "dead":
		return status.IntegrationRuntimeCrashed
	case "created":
		// A container that was created but never started, with no operator
		// marker (checked above), is a start that failed: `compose up` leaves
		// this state when the bind fails, for example on a port conflict.
		// Nothing but self-heal will start it, so it counts as a crash. The
		// monitor's restart cap bounds the retries, and `compose restart` on a
		// created container starts it. A deliberate stop writes the marker or
		// removes the container, so it never reaches this state.
		return status.IntegrationRuntimeCrashed
	case "paused":
		// Only an operator pauses a container, and restart cannot fix it.
		return status.IntegrationRuntimeStopped
	default:
		return status.IntegrationRuntimeUnknown
	}
}

// bridgeStoppedByOperator reports whether the node manifest carries the durable
// stopped marker for the bridge module. It reads the manifest read-only; an
// unreadable manifest records no intent.
func bridgeStoppedByOperator(servicesDir string) bool {
	manifest, err := readManifestAt(filepath.Dir(servicesDir))
	if err != nil {
		return false
	}
	for _, s := range manifest.Services {
		if s.Name == whatsapp.ServiceName {
			return serviceStartDisabled(s)
		}
	}
	return false
}

// bridgeCandidate is one container compose lists for the bridge service.
type bridgeCandidate struct {
	State string
	// OneOff is true for a container created by `compose run`, which carries the
	// service label but is not the bridge replica.
	OneOff bool
}

// chooseBridgeContainer picks the container that stands for the bridge among
// those compose lists. A leftover exited one-off container must not make a
// healthy bridge read as crashed, so one-off containers are ignored; among the
// rest a running (or restarting) container wins, else the first one.
func chooseBridgeContainer(cands []bridgeCandidate) bridgeContainerObservation {
	var first *bridgeCandidate
	for i := range cands {
		c := &cands[i]
		if c.OneOff {
			continue
		}
		if c.State == "running" || c.State == "restarting" {
			return bridgeContainerObservation{Exists: true, State: c.State}
		}
		if first == nil {
			first = c
		}
	}
	if first == nil {
		return bridgeContainerObservation{}
	}
	return bridgeContainerObservation{Exists: true, State: first.State}
}

// maxInspectedBridgeContainers bounds how many listed containers one
// observation inspects.
const maxInspectedBridgeContainers = 8

// observeBridgeContainerState asks the container runtime for the bridge
// container, including a stopped one, and its state. With several containers
// it inspects each and chooses by chooseBridgeContainer.
func observeBridgeContainerState(ctx context.Context, project string) (bridgeContainerObservation, error) {
	ids, err := bridgeContainerIDs(ctx, project, true)
	if err != nil {
		return bridgeContainerObservation{}, err
	}
	// A bridge has one replica; more than a few listed containers is not a shape
	// to read a state from, and choosing among a truncated list could misreport
	// a running bridge as crashed. Report unknown instead of inspecting them all.
	if len(ids) > maxInspectedBridgeContainers {
		return bridgeContainerObservation{}, fmt.Errorf("container runtime listed %d bridge containers, more than the %d inspected", len(ids), maxInspectedBridgeContainers)
	}
	cands := make([]bridgeCandidate, 0, len(ids))
	for _, id := range ids {
		if !validContainerID(id) {
			return bridgeContainerObservation{}, fmt.Errorf("container runtime returned an unexpected container id")
		}
		out, err := catalog.SelectContainerRuntime().EngineCommandContext(ctx, inspectArgs(
			"{{.State.Status}}|{{index .Config.Labels \"com.docker.compose.oneoff\"}}", id)...).Output()
		if err != nil {
			return bridgeContainerObservation{}, err
		}
		state, oneOff, _ := strings.Cut(strings.TrimSpace(string(out)), "|")
		cands = append(cands, bridgeCandidate{State: state, OneOff: strings.EqualFold(strings.TrimSpace(oneOff), "true")})
	}
	return chooseBridgeContainer(cands), nil
}

// whatsappAccountRef returns the opaque tenant id persisted by provisioning. It
// deliberately falls back to "default" rather than any bridge/WhatsApp identity,
// so the heartbeat never carries a phone number or wxid. The env value is
// filtered to the safe account-ref character set before it can reach the
// heartbeat or a log line.
func whatsappAccountRef(env map[string]string) string {
	if id := sanitizeTenantID(strings.TrimSpace(env["TENANT_ID"])); id != "" {
		return id
	}
	return "default"
}

// sanitizeTenantID keeps only letters, digits, '.', '_', '+' and '-' (the same
// rule as bridge_version) and caps the result at 64 bytes. Anything else,
// including control characters and ANSI escapes, is dropped.
func sanitizeTenantID(s string) string {
	const maxLen = 64
	var b strings.Builder
	for i := 0; i < len(s) && b.Len() < maxLen; i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '+' || c == '-' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// restartWhatsAppBridge restarts the managed bridge's compose service. It never
// runs `down`, so the Postgres sidecar holding the Baileys auth state (and the
// linked WhatsApp session) is preserved.
func restartWhatsAppBridge(ctx context.Context, servicesDir string) error {
	project := whatsapp.ProjectName(servicesDir)
	args := bridgeComposeArgs(project, whatsapp.ComposePath(servicesDir), whatsapp.EnvPath(servicesDir),
		"restart", whatsapp.BridgeService)
	out, err := runBridgeCompose(ctx, args...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("docker compose restart failed: %w: %s", err, msg)
		}
		return fmt.Errorf("docker compose restart failed: %w", err)
	}
	return nil
}
