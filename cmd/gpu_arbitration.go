package cmd

import (
	"fmt"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

// GPU arbitration from the CLI and boot paths. internal/jobs owns the
// admission decision, the preemption markers and the restore; these helpers
// only bridge the cmd start/stop paths to it.

// cliGPUJobContext prints arbitration progress the way the CLI start paths do.
func cliGPUJobContext() jobs.JobContext {
	return jobs.JobContext{LogFn: func(_ string, msg string) {
		fmt.Printf("   %s\n", strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(msg), "-")))
	}}
}

// gpuArbitrationConfigDir resolves the manifest directory, or "" when there
// is no manifest (nothing to arbitrate).
var gpuArbitrationConfigDir = func() string {
	_, configDir, err := findAndReadManifest()
	if err != nil {
		return ""
	}
	return configDir
}

// admitGPUForStart runs GPU admission before a CLI or boot start of a service
// that declares a gpu block or is still marked preempted, returning the
// services it stopped. Other services are untouched.
func admitGPUForStart(serviceName string, svc Service) ([]string, error) {
	if svc.GPU == nil && svc.PreemptedBy == "" {
		return nil, nil
	}
	configDir := gpuArbitrationConfigDir()
	if configDir == "" {
		return nil, nil
	}
	return jobs.NewServiceHandler(configDir).AdmitGPUStart(cliGPUJobContext(), serviceName)
}

// rollbackGPUPreemption restarts the services admission stopped for
// serviceName when its start then failed and it is not running.
func rollbackGPUPreemption(serviceName string, preempted []string) {
	configDir := gpuArbitrationConfigDir()
	if configDir == "" || len(preempted) == 0 {
		return
	}
	h := jobs.NewServiceHandler(configDir)
	if h.ServiceRunning(serviceName) {
		return
	}
	if err := h.RollbackPreemption(cliGPUJobContext(), serviceName, preempted); err != nil {
		fmt.Printf("   ⚠️  %v\n", err)
	}
}

// restoreStaleGPUPreemptions runs after a boot pass: services whose
// preemptor did not come up (or is gone or operator-stopped) are restarted
// instead of staying down until the next operator action.
func restoreStaleGPUPreemptions(configDir string) {
	if configDir == "" {
		return
	}
	restored, err := jobs.NewServiceHandler(configDir).RestoreStalePreemptions(cliGPUJobContext())
	for _, name := range restored {
		fmt.Printf("   Restarted %s: the service that preempted it is not holding the GPU\n", name)
	}
	if err != nil {
		fmt.Printf("   ⚠️  %v\n", err)
	}
}

// clearGPUPreemptionAfterStart ends a preemption once the service is up.
func clearGPUPreemptionAfterStart(serviceName string, svc Service) {
	if svc.PreemptedBy == "" {
		return
	}
	configDir := gpuArbitrationConfigDir()
	if configDir == "" {
		return
	}
	if err := jobs.NewServiceHandler(configDir).ClearPreemption(serviceName); err != nil {
		fmt.Printf("   could not clear preemption marker for %s: %v\n", serviceName, err)
	}
}

// afterOperatorStop is called once an operator stop of serviceName has
// succeeded (desired_status: stopped already written). It drops the
// service's own preemption marker, since the operator stop is now why it is
// down, and restarts the services it had preempted for the GPU. Failures are
// reported, never fatal: the stop itself already succeeded. quiet suppresses
// output for callers that own the terminal (the control-center TUI).
func afterOperatorStop(configDir, serviceName string, quiet bool) {
	if configDir == "" {
		return
	}
	printf := func(format string, args ...any) {
		if !quiet {
			fmt.Printf(format, args...)
		}
	}
	ctx := cliGPUJobContext()
	if quiet {
		ctx = jobs.JobContext{LogFn: func(string, string) {}}
	}
	h := jobs.NewServiceHandler(configDir)
	if err := h.ClearPreemption(serviceName); err != nil {
		printf("   could not clear preemption marker for %s: %v\n", serviceName, err)
	}
	restored, err := h.RestorePreempted(ctx, serviceName)
	for _, name := range restored {
		printf("   ✅ Restarted %s (had been preempted for the GPU by %s)\n", name, serviceName)
	}
	if err != nil {
		printf("   ⚠️  %v\n", err)
	}
}

// gpuArbitrationSummary renders a service's gpu block for `citadel status`:
// priority, whether it can be preempted, and the VRAM admission reserves for
// it. Empty for a service without a gpu block.
func gpuArbitrationSummary(svc Service) string {
	if svc.GPU == nil {
		return ""
	}
	parts := []string{fmt.Sprintf("priority %d", svc.GPU.Priority)}
	if svc.GPU.IsPreemptible() {
		parts = append(parts, "preemptible")
	} else {
		parts = append(parts, "not preemptible")
	}
	switch reserve := svc.GPU.VRAMMB; {
	case reserve > 0:
		parts = append(parts, fmt.Sprintf("reserves %d MB", reserve))
	default:
		if est := status.EngineVRAMEstimateMB(svc.Name); est > 0 {
			parts = append(parts, fmt.Sprintf("reserves ~%d MB (engine estimate)", est))
		} else {
			parts = append(parts, "VRAM requirement unknown (set gpu.vram_mb)")
		}
	}
	return strings.Join(parts, ", ")
}
