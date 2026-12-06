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
	go m.Run(w.ctx)
	return m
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
func integrationDeclarations() []status.IntegrationDeclaration {
	// Self-heal a deployed bridge from before the registry existed, so the
	// monitor does not depend on the gateway having run the backfill.
	backfillWhatsAppRegistryEntry()

	entries, err := provisionedRegistry().List()
	if err != nil {
		return nil
	}
	servicesDir, dirErr := servicesDirForNode()
	env := map[string]string{}
	if dirErr == nil {
		if loaded, err := whatsapp.LoadEnv(servicesDir); err == nil {
			env = loaded
		}
	}

	out := make([]status.IntegrationDeclaration, 0, len(entries))
	for _, e := range entries {
		switch e.Name {
		case whatsapp.ServiceName:
			if e.Port <= 0 {
				continue
			}
			managed := dirErr == nil && whatsapp.IsDeployed(servicesDir)
			d := status.IntegrationDeclaration{
				Integration:   "whatsapp",
				AccountRef:    whatsappAccountRef(env),
				BaseURL:       fmt.Sprintf("http://127.0.0.1:%d", e.Port),
				APIKey:        env["TENANT_API_KEY"],
				BridgeVersion: env["BRIDGE_VERSION"],
				Managed:       managed,
			}
			if managed {
				dir := servicesDir
				d.Restart = func(ctx context.Context) error {
					return restartWhatsAppBridge(ctx, dir)
				}
			}
			out = append(out, d)
		}
	}
	return out
}

// whatsappAccountRef returns the opaque tenant id persisted by provisioning. It
// deliberately falls back to "default" rather than any bridge/WhatsApp identity,
// so the heartbeat never carries a phone number or wxid.
func whatsappAccountRef(env map[string]string) string {
	if id := strings.TrimSpace(env["TENANT_ID"]); id != "" {
		return id
	}
	return "default"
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
