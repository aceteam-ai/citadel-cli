package cmd

import (
	"fmt"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/clilog"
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

// beginGPUStart runs GPU admission before a CLI, boot or TUI start of a
// service that declares a gpu block or is still marked preempted. It holds
// the node's GPU transition lock until Finish, which runs the post-start
// placement check, restores the services it preempted when the start fails,
// and clears the service's own preemption marker when it succeeds. Other
// services get a nil *jobs.GPUStart, whose Finish only returns its argument.
// quiet routes progress to the CLI log instead of stdout, for the TUI.
//
// A caller that passes configDir may be iterating over a manifest it read
// before an earlier start in the same pass preempted this service, so svc is
// re-read from that directory before deciding. Callers without a configDir
// pass a service they have just read.
func beginGPUStart(configDir, serviceName string, svc Service, quiet bool) (*jobs.GPUStart, error) {
	if configDir != "" {
		if manifest, err := readManifestAt(configDir); err == nil {
			for _, s := range manifest.Services {
				if s.Name == serviceName {
					svc = s
					break
				}
			}
		}
	}
	if svc.GPU == nil && svc.PreemptedBy == "" {
		return nil, nil
	}
	if configDir == "" {
		configDir = gpuArbitrationConfigDir()
	}
	if configDir == "" {
		return nil, nil
	}
	ctx := cliGPUJobContext()
	if quiet {
		ctx = jobs.JobContext{LogFn: func(level, msg string) {
			clilog.Writef(level, "%s", strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(msg), "-")))
		}}
	}
	return jobs.NewServiceHandler(configDir).BeginGPUStart(ctx, serviceName)
}

// gpuAdmittedStart runs start between beginGPUStart and Finish.
func gpuAdmittedStart(configDir, serviceName string, svc Service, quiet bool, start func() error) error {
	gs, err := beginGPUStart(configDir, serviceName, svc, quiet)
	if err != nil {
		return err
	}
	return gs.Finish(start())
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
