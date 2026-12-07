package cmd

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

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
				// Evaluated inside the monitor pass, not on the Collect path: a
				// stopped container means the operator no longer wants the bridge
				// running, so self-heal must not restart it.
				d.Running = func() bool { return whatsappBridgeRunning(project) }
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
	whatsappBridgeRunning = bridgeContainerRunning
	whatsappRestartBridge = restartWhatsAppBridge
)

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
