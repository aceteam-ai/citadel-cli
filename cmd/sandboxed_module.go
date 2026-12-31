package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

// The heartbeat uses the same runtime and host-exposure probe as dispatch.
// It runs on every collection because running container bindings can drift.
// sandboxedModuleCapability is the CollectorConfig.SandboxedModules provider.
func sandboxedModuleCapability() *status.SandboxedModuleCapability {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st := jobs.ProbeSandboxedRuntime(ctx)
	return &status.SandboxedModuleCapability{Available: st.Available, Reason: st.Reason}
}

// citadel-cli#1293: a sandboxed module's internal bridge still routes to its
// gateway, which is this host, so an engine published on all interfaces is
// reachable from the untrusted parser. The dispatch guard refuses while any
// is; this wires a strict configuration and live-runtime inspection.
func init() {
	jobs.SetSandboxHostExposureSource(sandboxHostExposedServices)
}

// sandboxExposureDoctorNote is the `citadel doctor` line printed under any
// engine exposure warning, so the operator learns why sandboxed jobs refuse.
const sandboxExposureDoctorNote = "sandboxed helper modules are refused on this node while an engine is published on all interfaces: " +
	"a sandboxed container can reach the host through its network gateway."

// sandboxHostExposedServices checks desired configuration and running
// containers. Any unknown result refuses dispatch.
func sandboxHostExposedServices(ctx context.Context, rt catalog.ContainerRuntime) ([]string, error) {
	if err := sandboxFirewallReady(ctx); err != nil {
		return nil, fmt.Errorf("host-input firewall unavailable: %w", err)
	}
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		return nil, err
	}
	configured, err := strictExposedManifestServices(manifest, configDir)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	live, err := runningHostExposures(ctx, rt)
	if err != nil {
		return nil, err
	}
	return append(configured, live...), nil
}
