// cmd/run.go
package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	internalServices "github.com/aceteam-ai/citadel-cli/internal/services"
	"github.com/aceteam-ai/citadel-cli/services"

	"github.com/spf13/cobra"
)

var detachRun bool
var restartServices bool

// runCmd represents the run command
var runCmd = &cobra.Command{
	Use:   "run [service]",
	Short: "Start services (all if no service specified, or a specific one)",
	Long: fmt.Sprintf(`Starts services and adds them to the manifest for tracking.

When a service name is provided, it is added to the manifest (if not already present)
and started. When no service is specified, all services in the manifest are started.

Use --restart to restart running services instead of starting fresh.

Note: For production use, consider 'citadel work' which starts services AND runs
the job worker in a single command.

Available services: %s`, strings.Join(services.GetAvailableServices(), ", ")),
	Example: `  # Start a specific service (adds to manifest)
  citadel run vllm

  # Start all services in the manifest
  citadel run

  # Restart all services
  citadel run --restart

  # Start in foreground mode
  citadel run ollama --detach=false

  # Reserve the GPU exclusively for one service, evicting everything else non-pinned first
  citadel run bonsai --exclusive --detach=false

  # Run a heavy command in the host's heavy slot (queues instead of stacking)
  citadel run --class heavy -- go test ./...

  # Recommended: Start services + worker together
  citadel work --mode=nexus`,
	Args: runCmdArgs,
	Run: func(cmd *cobra.Command, args []string) {
		if runCmdDispatchClass(cmd, args) {
			return
		}
		if runCmdDispatchExclusive(cmd, args) {
			return
		}
		if restartServices {
			// Restart mode
			restartAllServices()
			return
		}

		if len(args) == 0 {
			// No service specified - start all manifest services
			runAllServices()
			return
		}

		// Start specific service
		serviceName := args[0]
		runSingleService(serviceName)
	},
}

// runAllServices starts all services defined in the manifest.
func runAllServices() {
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		fmt.Fprintln(os.Stderr, "   Hint: Run 'citadel run <service>' to create a configuration.")
		os.Exit(1)
	}

	if len(manifest.Services) == 0 {
		fmt.Println("No services configured in manifest.")
		fmt.Println("   Hint: Run 'citadel run <service>' to add and start a service.")
		return
	}

	fmt.Printf("--- 🚀 Starting %d service(s) ---\n", len(manifest.Services))

	// A failed start ends the pass, but services an earlier start preempted
	// must not stay down because of it.
	exitAfterRestore := func() {
		restoreStaleGPUPreemptions(configDir)
		os.Exit(1)
	}
	for _, service := range manifest.Services {
		// An earlier start in this pass may have preempted this service:
		// decide from the manifest on disk, not the snapshot.
		manifest, service = refreshManifestService(configDir, manifest, service)
		// Honor a durable "stopped" marker: a service a remote MODULE_SET set to
		// stopped stays installed but must NOT be composed up on boot, or the stop
		// would silently come back on the next restart (aceteam#5280).
		if serviceStartDisabled(service) {
			fmt.Printf("⏸️  Skipping stopped service: %s (desired_status: stopped)\n", service.Name)
			continue
		}
		// A service GPU admission preempted stays down while its preemptor
		// holds the GPU; it is restarted when the preemptor stops.
		if by, held := servicePreemptionHeld(manifest, service); held {
			fmt.Printf("⏸️  Skipping preempted service: %s (GPU held by %s)\n", service.Name, by)
			continue
		}

		serviceType := determineServiceType(service)

		if serviceType == internalServices.ServiceTypeNative {
			fmt.Printf("🚀 Starting service: %s (native)\n", service.Name)
			warnIfOllamaPolicyIgnoredNative(service)
			if err := withLocalServiceStartGuard(configDir, service.Name, func() error {
				return startNativeService(service.Name, configDir)
			}); err != nil {
				var refused *jobs.GPUAdmissionError
				if errors.As(err, &refused) {
					fmt.Fprintf(os.Stderr, "   ⚠️  Not starting %s: %v\n", service.Name, err)
					continue
				}
				fmt.Fprintf(os.Stderr, "   ❌ Failed to start service %s: %v\n", service.Name, err)
				fmt.Fprintf(os.Stderr, "   Hint: Run 'citadel logs %s' to see detailed output.\n", service.Name)
				exitAfterRestore()
			}
		} else {
			// Validate that compose file path stays within config directory (prevent path traversal)
			fullComposePath, err := platform.ValidatePathWithinDir(configDir, service.ComposeFile)
			if err != nil {
				fmt.Fprintf(os.Stderr, "   ❌ Invalid compose file path for %s: %v\n", service.Name, err)
				exitAfterRestore()
			}
			fmt.Printf("🚀 Starting service: %s\n", service.Name)
			if err := withLocalServiceStartGuard(configDir, service.Name, func() error {
				return startService(service.Name, fullComposePath)
			}); err != nil {
				// A GPU admission refusal leaves this one service down; the
				// rest of the node still starts.
				var refused *jobs.GPUAdmissionError
				if errors.As(err, &refused) {
					fmt.Fprintf(os.Stderr, "   ⚠️  Not starting %s: %v\n", service.Name, err)
					continue
				}
				fmt.Fprintf(os.Stderr, "   ❌ Failed to start service %s: %v\n", service.Name, err)
				fmt.Fprintf(os.Stderr, "   Hint: Run 'citadel logs %s' to see detailed output.\n", service.Name)
				exitAfterRestore()
			}
		}
		fmt.Printf("   ✅ Service %s is up.\n", service.Name)
		if service.Name == "ollama" && resolveNodeDirOverride() == "" {
			reconcileInstalledWebUI(context.Background())
		}
	}

	restoreStaleGPUPreemptions(configDir)

	fmt.Println("\n🎉 All services are running.")

	// Try to sync SSH keys if configured
	syncSSHKeysIfConfigured(configDir)
}

// serviceIsKnown reports whether a service name is runnable: it is either an
// embedded/catalog service (in services.ServiceMap) or a module-installed
// service already tracked in the node manifest. The manifest is the source of
// truth for installed/module services, so checking both lets `citadel run
// <name>` accept services added via `citadel module install`.
func serviceIsKnown(serviceName string, manifest *CitadelManifest) bool {
	if _, ok := services.ServiceMap[serviceName]; ok {
		return true
	}
	return hasService(manifest, serviceName)
}

// knownServiceNames returns a sorted, deduplicated list of runnable service
// names: the embedded/catalog services plus any module-installed services from
// the manifest. Used for the "Available services" hint on an unknown name.
func knownServiceNames(manifest *CitadelManifest) []string {
	names := services.GetAvailableServices() // already sorted
	seen := make(map[string]struct{}, len(names))
	for _, n := range names {
		seen[n] = struct{}{}
	}
	extra := make([]string, 0)
	for _, s := range manifest.Services {
		if _, ok := seen[s.Name]; ok {
			continue
		}
		seen[s.Name] = struct{}{}
		extra = append(extra, s.Name)
	}
	sort.Strings(extra)
	return append(names, extra...)
}

// runSingleService adds a service to the manifest (if needed) and starts it.
func runSingleService(serviceName string) {
	configDir, err := localServiceConfigDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ Failed to resolve configuration: %v\n", err)
		os.Exit(1)
	}
	if err := runSingleServiceApply(configDir, serviceName, func(name, path string) error { return startService(name, path) }); err != nil {
		fmt.Fprintf(os.Stderr, "❌ Failed to start service '%s': %v\n", serviceName, err)
		os.Exit(1)
	}
	if serviceName == "ollama" && resolveNodeDirOverride() == "" {
		reconcileInstalledWebUI(context.Background())
	}

	if detachRun {
		fmt.Printf("\n✅ Service '%s' is running.\n", serviceName)
		fmt.Printf("   - To see logs, run: citadel logs %s -f\n", serviceName)
		fmt.Printf("   - To stop, run: citadel stop %s\n", serviceName)
	}
}

// Admission covers the initial bootstrap, embedded compose materialization,
// registration, desired-status write, and actual start. The old split path
// wrote the first three before checking an active fine-tune hold.
func runSingleServiceApply(configDir, serviceName string, startFn func(string, string) error, gpuCount ...func() int) error {
	probe := platform.NvidiaGPUCountForCompose
	if len(gpuCount) > 0 {
		probe = gpuCount[0]
	}
	return runSingleServiceApplyForHost(configDir, serviceName, startFn, probe, adoptExternalEngineForStart)
}

func runSingleServiceApplyForHost(configDir, serviceName string, startFn func(string, string) error, probe func() int, adopt func(string) (string, bool)) error {
	return withLocalServiceStartGuardSource(configDir, serviceName, func(source nodeDirSource) error {
		return runSingleServiceApplyLockedForHost(configDir, source, serviceName, startFn, probe, adopt)
	})
}

// Caller holds the global pointer lock followed by this node's reservation
// lock. Every read and write stays on the captured node directory.
func runSingleServiceApplyLocked(configDir string, source nodeDirSource, serviceName string, startFn func(string, string) error, gpuCount ...func() int) error {
	probe := platform.NvidiaGPUCountForCompose
	if len(gpuCount) > 0 {
		probe = gpuCount[0]
	}
	return runSingleServiceApplyLockedForHost(configDir, source, serviceName, startFn, probe, adoptExternalEngineForStart)
}

func runSingleServiceApplyLockedForHost(configDir string, source nodeDirSource, serviceName string, startFn func(string, string) error, probe func() int, adopt func(string) (string, bool)) error {
	// Refuse before bootstrap, compose publication, registration or clearing a
	// durable stopped marker. The pointer and reservation guards are still held.
	if adopted, err := serviceStartAdmissionForHost(serviceName, probe, adopt); err != nil || adopted {
		if err != nil {
			return err
		}
		return clearAdoptedServiceStoppedMarker(configDir, serviceName)
	}
	manifest, _, err := findOrCreateManifestLockedAt(configDir, source)
	if err != nil {
		return fmt.Errorf("initialize configuration: %w", err)
	}
	if !serviceIsKnown(serviceName, manifest) {
		return fmt.Errorf("unknown service %q (available: %s)", serviceName, strings.Join(knownServiceNames(manifest), ", "))
	}
	if err := ensureComposeFile(configDir, serviceName); err != nil {
		return fmt.Errorf("create compose file: %w", err)
	}
	composePath := filepath.Join(configDir, "services", serviceName+".yml")
	if !hasService(manifest, serviceName) {
		if err := addServiceToManifest(configDir, serviceName); err != nil {
			return fmt.Errorf("register service: %w", err)
		}
		fmt.Printf("✅ Added '%s' to manifest\n", serviceName)
	}
	return startRunServiceUnchecked(configDir, serviceName, composePath, startFn)
}

// startRunService keeps `citadel run <name>`'s explicit start intent and
// compose-up in the same fine-tune reservation critical section. The start
// function is injectable so a denied held tag is tested without Docker.
func startRunService(configDir, serviceName, composePath string, startFn func(string, string) error) error {
	return withLocalServiceStartGuard(configDir, serviceName, func() error {
		return startRunServiceUnchecked(configDir, serviceName, composePath, startFn)
	})
}

// Caller already owns reservation.lock (runSingleServiceApply or the guard).
func startRunServiceUnchecked(configDir, serviceName, composePath string, startFn func(string, string) error) error {
	if err := setServiceDesiredStatus(configDir, serviceName, ""); err != nil {
		fmt.Fprintf(os.Stderr, "⚠️  Could not clear stopped marker for %s: %v\n", serviceName, err)
	}
	fmt.Printf("--- 🚀 Starting service: %s ---\n", serviceName)
	return startFn(serviceName, composePath)
}

// restartAllServices restarts all services defined in the manifest.
func restartAllServices() {
	manifest, configDir, err := findAndReadManifest()
	if err != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", err)
		os.Exit(1)
	}

	if len(manifest.Services) == 0 {
		fmt.Println("No services configured in manifest.")
		return
	}

	fmt.Printf("--- 🔄 Restarting %d service(s) ---\n", len(manifest.Services))

	// Preflight (citadel #767): checked once, not per-service, since
	// composeCommand below always resolves to the same engine for every
	// iteration. Refuse ONLY when the CLI is missing (every compose call
	// below would fail immediately anyway); a daemon that failed to answer
	// the preflight's probe is a warning, not a refusal -- it may simply be
	// slow, and each `compose restart` below already surfaces docker's own
	// error if it truly is unreachable. See platform.PreflightDockerStart.
	rt := catalog.SelectContainerRuntime()
	if refuseErr, warning := platform.PreflightDockerStart(rt.EngineBin); refuseErr != nil {
		fmt.Fprintf(os.Stderr, "❌ %v\n", refuseErr)
		os.Exit(1)
	} else if warning != "" {
		fmt.Printf("⚠️  %s\n", warning)
	}

	for _, service := range manifest.Services {
		// An earlier restart in this pass may have preempted this service:
		// decide from the manifest on disk, not the snapshot.
		manifest, service = refreshManifestService(configDir, manifest, service)
		// A service GPU admission preempted stays down while its preemptor
		// holds the GPU, as on boot.
		if by, held := servicePreemptionHeld(manifest, service); held {
			fmt.Printf("⏸️  Skipping preempted service: %s (GPU held by %s)\n", service.Name, by)
			continue
		}
		// Validate that compose file path stays within config directory (prevent path traversal)
		fullComposePath, err := platform.ValidatePathWithinDir(configDir, service.ComposeFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "   ❌ Invalid compose file path for %s: %v\n", service.Name, err)
			continue
		}
		fmt.Printf("🔄 Restarting service: %s\n", service.Name)

		// aceteam-ai/citadel-cli#2067: refuse the compose invocation when the
		// node workspace cannot be resolved -- a workspace-binding compose must
		// never interpolate its ${CITADEL_WORKSPACE:-...} home default. Every
		// other citadel `up` call site is guarded too (startService via
		// composeEnvForStrictServiceStart, controlcenter start/restart,
		// module_update composeUpDetached, compose_refresh
		// enginePortRecreator, bridge up/force-recreate up).
		if err := requireWorkspaceForComposeUp(); err != nil {
			fmt.Fprintf(os.Stderr, "   ❌ Failed to restart service %s: %v\n", service.Name, err)
			continue
		}

		restartArgs := append(composeFileArgs(fullComposePath, fullComposePath), "restart")
		composeCmd := composeCommandFor(rt, restartArgs...)
		var output []byte
		err = withLocalServiceStartGuard(configDir, service.Name, func() error {
			return gpuAdmittedStart(configDir, service.Name, service, false, func() error {
				var startErr error
				output, startErr = composeCmd.CombinedOutput()
				return startErr
			})
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "   ❌ Failed to restart service %s: %v %s\n", service.Name, err, string(output))
		} else {
			fmt.Printf("   ✅ Service %s restarted.\n", service.Name)
		}
	}

	fmt.Println("\n🎉 All services have been restarted.")
}

// syncSSHKeysIfConfigured attempts to sync SSH keys if configuration exists.
// Silently does nothing if SSH sync is not configured.
func syncSSHKeysIfConfigured(configDir string) {
	config, err := nexus.LoadSSHSyncConfig(configDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "   ⚠️ SSH sync config error: %v\n", err)
		return
	}
	if config == nil {
		// Not configured, silently skip
		return
	}

	fmt.Println("   - Syncing SSH authorized keys...")
	if ran, err := syncAuthorizedKeysIfAllowed(nodePermissionsDir(), *config, nexus.SyncAuthorizedKeys); err != nil {
		fmt.Fprintf(os.Stderr, "   ⚠️ SSH key sync failed: %v\n", err)
	} else if ran {
		fmt.Println("   ✅ SSH keys synchronized")
	}
}

func init() {
	rootCmd.AddCommand(runCmd)
	runCmd.Flags().BoolVarP(&detachRun, "detach", "d", true, "Run in detached mode (background).")
	runCmd.Flags().BoolVarP(&forceRecreate, "force", "f", false, "Force recreate containers without prompting.")
	runCmd.Flags().BoolVarP(&restartServices, "restart", "r", false, "Restart services instead of starting fresh.")
}
