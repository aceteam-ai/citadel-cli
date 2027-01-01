// cmd/service.go
// Shared service management helper functions
package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/externalengine"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/services"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	svcports "github.com/aceteam-ai/citadel-cli/services"
)

// forceRecreate controls whether to prompt user when containers exist
var forceRecreate bool

// composeEnv returns the process environment for a `docker compose` invocation
// in the cmd/ (CLI + TUI) tree, guaranteeing the citadel-owned host-port vars
// are present so compose templates that defer their host publish to the guarded
// ${CITADEL_*_HOST_PORT:?...} form (llamacpp/vllm/extraction/diffusers, #410)
// resolve.
//
// Before this helper, only the job-driven paths (internal/jobs) injected these
// vars; every cmd/ compose-up site (startService, ccStartService, `citadel run`)
// inherited a bare os.Environ() and so failed the :? guard on v2.57.0 for those
// four services. Every compose-up site in this tree MUST build its command
// environment from this helper. Mirrors internal/jobs.ServiceHandler.composeEnv.
//
// It also guarantees CITADEL_WORKSPACE is set to an absolute workspace path so
// compose files that bind-mount the node workspace interpolate on read-only
// invocations too (`citadel status` ps, logs, down) instead of dying on an
// unset variable (#525, #1783). transcribe still uses the strict
// ${CITADEL_WORKSPACE:?...} guard, while meeting has a `:-` default only for a
// manual `docker compose down`; neither is allowed to be the citadel path's
// source of truth. Resolution mirrors the worker (env > ~/citadel-node/workspace
// default via resolveWorkspaceDir); an empty value is never injected.
func composeEnv() []string {
	env := os.Environ()
	if ws := resolveWorkspaceDir(); ws != "" {
		env = append(env, "CITADEL_WORKSPACE="+ws)
	}
	return append(env, svcports.HostPortEnv()...)
}

// composeEnvProbe returns the environment for READ-ONLY compose invocations
// (`ps` health probes): identical to composeEnv -- workspace plus the citadel
// host-port vars a `:?`-guarded file interpolates -- except the workspace is
// resolved with workspaceDirPathAbs, which creates nothing and warns on
// nothing (aceteam-ai/citadel-cli#2067). A health probe must not materialize
// the workspace directory as a side effect.
func composeEnvProbe() []string {
	env := os.Environ()
	if ws := workspaceDirPathAbs(); ws != "" {
		env = append(env, "CITADEL_WORKSPACE="+ws)
	}
	return append(env, svcports.HostPortEnv()...)
}

// requireWorkspaceForComposeUp refuses a compose-up path when the node
// workspace cannot be resolved (aceteam-ai/citadel-cli#2067). A citadel path
// that runs compose with an unresolved workspace would inject no
// CITADEL_WORKSPACE, and a workspace-binding compose file (meeting's
// ${CITADEL_WORKSPACE:-...} default) then binds the home default of whoever
// runs compose -- a silent fail-open. Refuse loudly instead.
func requireWorkspaceForComposeUp() error {
	if resolveWorkspaceDir() == "" {
		return fmt.Errorf("cannot resolve the node workspace; refusing to run compose -- a workspace bind would silently fall back to the compose file's default (#2067)")
	}
	return nil
}

// composeCommand builds an *exec.Cmd for a `docker/podman compose` invocation
// against a citadel-owned compose file, guaranteeing the two invariants every
// cmd/ (CLI + TUI) compose call site needs:
//
//  1. The correct container runtime: it resolves catalog.SelectContainerRuntime()
//     (rootless podman preferred over docker, #348) and drives the invocation
//     through rt.Bin + rt.ComposeArgs(...), never a hardcoded "docker".
//  2. The citadel-owned host-port env (composeEnv -> services.HostPortEnv), so
//     compose templates that defer their host publish to a ${CITADEL_*_HOST_PORT}
//     token (llamacpp/vllm/extraction/diffusers, #410; the bare bind-hatch form
//     since #1023/#1060) resolve instead of an empty/broken host port. vllm's
//     guard was dropped for the two-substitution bind hatch (#1023); the same for
//     extraction/diffusers (#1060). citadel ALWAYS injects the var, so the bare
//     token is safe.
//
// Callers pass their compose args verbatim (e.g. "-f", path, "restart" or
// "-f", path, "ps", "--format", "json") and invoke
// .Run()/.Output()/.CombinedOutput() on the result. Every cmd/ compose call site
// that interpolates a citadel compose file MUST route through this; a bare
// exec.Command("docker", "compose", ...) reintroduces the v2.57.0 regression
// where `citadel run --restart` and `citadel status` failed the :? guard (#426).
func composeCommand(args ...string) *exec.Cmd {
	return composeCommandFor(catalog.SelectContainerRuntime(), args...)
}

// composeCommandFor is composeCommand's variant for callers that already
// resolved a catalog.ContainerRuntime (e.g. because they also need it for a
// platform.PreflightDockerStart check) and want to avoid a second, redundant
// catalog.SelectContainerRuntime() call -- which re-probes podman/docker on
// the host, not merely reads a cached value.
//
// Routes args through composeArgsWithProject (citadel#856) so EVERY caller of
// composeCommand/composeCommandFor -- composeServiceState's `ps`,
// restartAllServices' `restart` -- picks up --node-dir's compose-project
// scoping automatically, with no per-caller change and no behavior change at
// all when no override is active (composeArgsWithProject returns args
// unchanged in that case).
func composeCommandFor(rt catalog.ContainerRuntime, args ...string) *exec.Cmd {
	cmd := exec.Command(rt.Bin, rt.ComposeArgs(composeArgsWithProject(args)...)...)
	cmd.Env = composeEnv()
	return cmd
}

// removeLegacyCitadelProject is the cmd/-tree wrapper around the transitional
// cleanup for the compose project-name unification (#528): it force-removes any
// containers still living under the legacy per-service project
// "citadel-<name>" so the no-`-p` compose invocations (the standardized
// convention; default project = compose dir basename, "services") neither miss
// them on `down` nor conflict with them on `up` (a pinned container_name owned
// by another compose project makes `up` fail; --force-recreate does not clear a
// cross-project name conflict). Resolves the engine binary through the same
// runtime selection composeCommand uses. Best-effort: no error surface.
func removeLegacyCitadelProject(name string) {
	rt := catalog.SelectContainerRuntime()
	compose.RemoveLegacyProjectContainers(rt.EngineBin, name)
}

// removeLegacyCitadelProjectFn is the seam tests use to observe whether the
// legacy-project cleanup (an engine call) ran, without a real container engine.
var removeLegacyCitadelProjectFn = removeLegacyCitadelProject

// prepareCacheDirectories creates the cache directories for all services.
func prepareCacheDirectories() error {
	cacheBase, err := cacheBaseDirectory()
	if err != nil {
		return fmt.Errorf("could not find user home directory: %w", err)
	}

	// A list of all potential cache directories our services might use.
	dirsToCreate := []string{
		filepath.Join(cacheBase, "ollama"),
		filepath.Join(cacheBase, "vllm"),
		filepath.Join(cacheBase, "llamacpp"),
		filepath.Join(cacheBase, "sglang"),
		filepath.Join(cacheBase, "huggingface"),
	}

	fmt.Println("--- Preparing cache directories ---")
	// First, create the base directory
	if err := os.MkdirAll(cacheBase, 0755); err != nil {
		return fmt.Errorf("failed to create base cache directory %s: %w", cacheBase, err)
	}

	// Then create all the subdirectories
	for _, dir := range dirsToCreate {
		// 0655 permissions are rwx for user, group, and others.
		// This solves the Docker volume permission issue for the container user.
		if err := os.MkdirAll(dir, 0655); err != nil {
			return fmt.Errorf("failed to create cache directory %s: %w", dir, err)
		}
	}

	fmt.Println("✅ Cache directories are ready.")
	return nil
}

// ensureDefaultEngineCacheDir creates an embedded engine's default cache
// directory as the invoking user before compose up (citadel-cli#682). Docker
// creates a missing bind source as root, after which this user can never stage
// a model into it. Best effort: a failure is a warning and the start proceeds
// as before. Engines without an EngineCacheDirs entry are untouched.
func ensureDefaultEngineCacheDir(serviceName string) {
	base, err := cacheBaseDirectory()
	if err != nil {
		return
	}
	if _, err := svcports.EnsureEngineCacheDir(base, serviceName); err != nil {
		fmt.Printf("   ⚠️  %v\n", err)
	}
}

// Resolve without creating anything so fixtures can assert custody before I/O.
func cacheBaseDirectory() (string, error) {
	home, err := platform.HomeDir("")
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "citadel-cache"), nil
}

// startService starts a docker-based service using docker compose.
func startService(serviceName, composeFilePath string, gpuCount ...func() int) error {
	probe := platform.NvidiaGPUCountForCompose
	if len(gpuCount) > 0 {
		probe = gpuCount[0]
	}
	return startServiceForHost(serviceName, composeFilePath, probe, adoptExternalEngineForStart)
}

// launched is notified only after a successful compose-up, never for adoption
// or an already-running shortcut. Boot uses it to record teardown ownership.
func startServiceForHost(serviceName, composeFilePath string, probe func() int, adopt func(string) (string, bool), launched ...func()) error {
	return startServiceForHostMode(serviceName, composeFilePath, probe, adopt, false, launched...)
}

// Worker startup has no operator at stdin and must reconcile managed containers
// without prompting. Explicit CLI starts retain the interactive confirmation.
func startServiceForHostUnattended(serviceName, composeFilePath string, probe func() int, adopt func(string) (string, bool), launched ...func()) error {
	return startServiceForHostMode(serviceName, composeFilePath, probe, adopt, true, launched...)
}

func startServiceForHostMode(serviceName, composeFilePath string, probe func() int, adopt func(string) (string, bool), unattended bool, launched ...func()) (retErr error) {
	if adopted, err := serviceStartAdmissionForHost(serviceName, probe, adopt); adopted || err != nil {
		return err
	}
	if err := refuseManagedVLLMStart(serviceName); err != nil {
		return err
	}
	if composeFilePath == "" {
		return fmt.Errorf("service %s has no compose_file defined", serviceName)
	}

	// Read the manifest service entry ONCE, then resolve the #1023 host-bind hatch
	// (manifest bind: -> CITADEL_<SVC>_BIND env) and the #1209 ollama residency
	// policy (ollama_max_loaded_models: -> OLLAMA_MAX_LOADED_MODELS) from it. The
	// bind env is reused for the drift decision, the compose-up env, and the
	// exposure warning below so they can never disagree. An invalid bind or
	// policy value refuses loudly here (an operator can fix it) rather than
	// silently falling through to the compose/engine default.
	manifestSvc, _ := manifestServiceFor(serviceName)
	bindEnv, bindErr := serviceBindEnvMap(serviceName, manifestSvc.Bind)
	if bindErr != nil {
		return fmt.Errorf("cannot start %s: %w", serviceName, bindErr)
	}
	storeCfg := nodeModelStoreConfig()
	composeProcessEnv, policyErr := composeEnvForStrictServiceStart(serviceName, manifestSvc, bindEnv, storeCfg)
	if policyErr != nil {
		return fmt.Errorf("cannot start %s: %w", serviceName, policyErr)
	}

	// Module starts and manifest boot starts can bypass ensureComposeFile.
	// Reconcile only the canonical embedded file, before the running shortcut.
	if err := reconcileHostComposeForStart(serviceName, composeFilePath, platform.NvidiaGPUCountForCompose); err != nil {
		return err
	}
	if err := ensureAuxFilesForStart(serviceName, composeFilePath); err != nil {
		return err
	}

	// Warn (never refuse) when an embedded engine will be published on all
	// interfaces (aceteam-ai/citadel-cli#1023) -- either an opt-in `bind: all` or
	// an engine whose compose explicitly publishes on all interfaces. Reads the
	// materialized compose so a hand-edit is reflected too.
	if len(manifestSvc.ExtraArgs) > 0 {
		if err := requireComposeConsumesExtraArgs(serviceName, composeFilePath); err != nil {
			return fmt.Errorf("cannot start %s: %w", serviceName, err)
		}
	}
	if manifestSvc.MemoryLimit != "" {
		if err := requireComposeConsumesMemoryLimit(serviceName, composeFilePath); err != nil {
			return fmt.Errorf("cannot start %s: %w", serviceName, err)
		}
	}
	if _, hasStore := storeCfg.Roots[serviceName]; hasStore {
		if err := requireComposeConsumesModelStore(serviceName, composeFilePath); err != nil {
			return fmt.Errorf("cannot start %s: %w", serviceName, err)
		}
	} else {
		ensureDefaultEngineCacheDir(serviceName)
	}
	if composeContent, readErr := os.ReadFile(composeFilePath); readErr == nil {
		if warning := engineBindExposureWarning(serviceName, string(composeContent), bindEnv); warning != "" {
			fmt.Printf("   ⚠️  %s\n", warning)
		}
	}

	// Check for Mac-specific warnings
	if warning := macServiceWarning(serviceName); warning != "" {
		fmt.Printf("   ⚠️  %s\n", warning)
	}

	containerName := "citadel-" + serviceName

	// A running container is recreated through compose when its restart count
	// rises or an old wildcard bind needs the loopback template applied.
	recreateRunning := false

	// Resolve the container runtime once (podman rootless preferred over docker;
	// see catalog.SelectContainerRuntime) and drive every sub-command below
	// through it, so module containers run under the hardened runtime when
	// available and fall back to docker otherwise (#348). Engine sub-commands
	// (inspect/rm) use rt.EngineBin (never the podman-compose wrapper); the
	// compose-up below uses rt.Bin + rt.ComposePrefix.
	rt := catalog.SelectContainerRuntime()
	fmt.Printf("   Container runtime: %s\n", rt.Label())

	// Adopt an already-running EXTERNAL OpenAI-compat engine instead of launching
	// a competing container on its citadel-resolved host port
	// (aceteam-ai/citadel-cli#1081/#1084, RM-01). Checked before the inspect/
	// preflight/compose-up below so the boot-time start path (startManagedServices)
	// does not stand up a second vLLM on a port the vendor engine already owns, AND
	// so a docker-less box (the RM-01, whose vLLM runs under its own systemd) adopts
	// the external engine instead of failing the preflight. No-op unless the engine
	// is on the adoption allowlist and an OpenAI-compat engine answers there; when
	// the runtime IS reachable, a running citadel container of our own on the port
	// is ours and declines adoption (see maybeAdoptExternalEngineOnStart).
	// Skipped under a --node-dir/CITADEL_NODE_DIR override (containerName is
	// namespaced there; keep this off the shared-port probe to avoid surprising an
	// isolated target), matching the inspect block's own override caution below.
	if composeProjectOverride() == "" && adopt != nil {
		if msg, adopted := adopt(serviceName); adopted {
			fmt.Printf("   ✅ %s; not launching a citadel container\n", msg)
			return nil
		}
	}

	// Preflight (citadel #767): fail fast ONLY when the engine CLI is missing
	// (that exec would fail immediately anyway). A daemon that failed to
	// answer within the preflight's probe timeout is a warning, not a
	// refusal -- it may simply be slow (a busy/loaded host), and the
	// inspect/compose calls below already surface docker's own error if it
	// truly is unreachable. See platform.PreflightDockerStart.
	if refuseErr, warning := platform.PreflightDockerStart(rt.EngineBin); refuseErr != nil {
		return fmt.Errorf("cannot start %s: %s", serviceName, refuseErr)
	} else if warning != "" {
		fmt.Printf("   ⚠️  %s\n", warning)
	}

	// Check if container already exists and its state -- but ONLY when no
	// --node-dir/CITADEL_NODE_DIR override is active (citadel#856 review).
	// `docker inspect`/`docker rm -f` by bare container name is NOT a compose
	// action at all, so composeArgsWithProject's -p scoping (applied to the
	// `up` call below) cannot protect it: under an override, containerName is
	// the SAME global "citadel-<svc>" name a real node on this shared Docker
	// daemon may be using RIGHT NOW, and this pre-check would silently read
	// (or, with --force, DELETE) that real container -- the exact incident
	// class this flag exists to prevent, reintroduced through a path -p
	// scoping doesn't reach. Skipping it entirely under override is safe: the
	// project-scoped `up -d` below is self-sufficient for idempotency (it
	// manages containers under ITS OWN project) and, if containerName is
	// genuinely owned by a different project, fails LOUDLY on the conflict
	// (see composeFailureMessage) instead of this code silently acting on it
	// first.
	if composeProjectOverride() == "" {
		inspectCmd := exec.Command(rt.EngineBin, "inspect", "--format", "{{.State.Status}}", containerName)
		output, err := inspectCmd.Output()

		if err == nil {
			status := strings.TrimSpace(string(output))

			if status == "running" {
				// A container caught in a restart loop can look running for a
				// moment. Sample the restart count twice before treating it as
				// healthy during unattended worker reconciliation.
				if unattended && managedContainerRestartCountRising(rt.EngineBin, containerName) {
					fmt.Printf("   ♻️  Container %s is restarting; recreating it...\n", containerName)
					recreateRunning = true
				}
				// One-time loopback-bind drift remediation (aceteam-ai/citadel-cli#1030):
				// a node that took a #1025 binary via the re-exec auto-updater
				// refreshed <svc>.yml on disk to the loopback template but left the
				// prior container running on 0.0.0.0. Recreate it so the loopback
				// publish actually applies; otherwise leave a healthy already-running
				// container untouched. Gated (inside shouldRecreateForEngineBindDrift)
				// on the #1025 engine set, the materialized file being loopback-only
				// (loop guard), a live wildcard binding, and the
				// CITADEL_COMPOSE_NO_RECREATE_ON_UPGRADE opt-out.
				if !recreateRunning && shouldRecreateForEngineBindDrift(rt.EngineBin, serviceName, containerName, composeFilePath, bindEnv) {
					fmt.Printf("   ♻️  Container %s is published on all interfaces; recreating to apply the loopback bind...\n", containerName)
					recreateRunning = true
					// Fall through to the compose-up below with --force-recreate.
				}
				if !recreateRunning {
					// Container is already running - skip starting.
					fmt.Printf("   ✅ Container %s is already running.\n", containerName)
					return nil
				}
			} else {
				// Container exists but is stopped/exited/paused. The drift branch
				// above falls through to the compose-up (with --force-recreate)
				// instead of coming here, so a RUNNING container is never removed
				// by this stale-container path.
				if forceRecreate || unattended {
					// Worker startup and force mode remove the stale container
					// without reading stdin; only an explicit start prompts.
					fmt.Printf("   ♻️  Removing stale container %s...\n", containerName)
					rmCmd := exec.Command(rt.EngineBin, "rm", "-f", containerName)
					rmCmd.Run() // Ignore errors - container might already be gone
				} else {
					// Interactive mode: prompt user
					fmt.Printf("   ⚠️  Container %s exists but is %s.\n", containerName, status)
					fmt.Print("   Recreate container? (Y/n) ")
					response, err := readConfirmationLine(os.Stdin)
					if errors.Is(err, io.EOF) && response == "" {
						return fmt.Errorf("container %s needs recreation; run from an interactive terminal to confirm, or pass --force to recreate it without asking", containerName)
					} else if err != nil && !errors.Is(err, io.EOF) {
						return fmt.Errorf("read recreation confirmation: %w", err)
					}
					response = strings.TrimSpace(strings.ToLower(response))

					if response != "" && response != "y" && response != "yes" {
						return fmt.Errorf("container %s exists but is not running - user chose not to recreate", containerName)
					}

					// Remove the old container before recreating
					fmt.Printf("   ♻️  Removing stale container %s...\n", containerName)
					rmCmd := exec.Command(rt.EngineBin, "rm", "-f", containerName)
					rmCmd.Run() // Ignore errors
				}
			}
		}
	}

	// GPU admission for a service with a gpu block: stop lower-priority
	// preemptible services on the GPU, or refuse with the shortfall instead
	// of starting an engine that would spill to the CPU.
	// Finish runs the post-start placement check and, when the start fails,
	// restarts the services admission stopped for it.
	gpuStart, admitErr := beginGPUStart("", serviceName, manifestSvc, false)
	if admitErr != nil {
		return admitErr
	}
	defer func() { retErr = gpuStart.Finish(retErr) }()

	// Start the service (container either doesn't exist or was just removed)
	sandboxOverridePath := sandboxOverridePathFor(composeFilePath)
	requiredControllers, limitsErr := compose.RequiredLimitControllersFromFiles(composeFilePath, sandboxOverridePath)
	if limitsErr != nil {
		return fmt.Errorf("cannot inspect %s resource limits: %w", serviceName, limitsErr)
	}
	// citadel-cli#2171: the template's memory cap only becomes a limit when
	// the manifest sets memory_limit, so the controller is required only then.
	if manifestSvc.MemoryLimit != "" {
		requiredControllers = compose.WithMemoryController(requiredControllers)
	}
	if limitsErr := rt.PreflightLimitControllers(requiredControllers...); limitsErr != nil {
		return fmt.Errorf("cannot start %s: %w", serviceName, limitsErr)
	}
	if err := rt.PreflightNetworkNone(composeFilePath); err != nil {
		return fmt.Errorf("cannot start %s: %w", serviceName, err)
	}

	// A public workspace needs a live node guard and its helper around the
	// compose up. begin rewrites the installed file, so it runs before any copy.
	if isWorkspaceName(serviceName) {
		finishEgress, egressErr := nodeWorkspaceEgress.begin(composeFilePath, rt, func() error {
			return stopServiceByCompose(composeFilePath, false)
		})
		if egressErr != nil {
			return fmt.Errorf("cannot start %s: %w", serviceName, egressErr)
		}
		defer func() { retErr = finishEgress(retErr) }()
	}

	// Podman consumes NVIDIA devices through CDI rather than Docker's --gpus /
	// deploy reservation vocabulary. Rewrite a private temporary copy and leave
	// the installed compose source untouched.
	actualComposePath := composeFilePath
	if rt.EngineBin == "podman" {
		var cleanup func()
		var rewriteErr error
		actualComposePath, cleanup, rewriteErr = compose.MaterializePodmanGPUCompose(composeFilePath)
		if rewriteErr != nil {
			return fmt.Errorf("cannot translate %s GPU reservation for Podman: %w", serviceName, rewriteErr)
		}
		defer cleanup()
	}

	// On non-Linux platforms, strip GPU device reservations from compose file
	if !platform.IsLinux() {
		content, readErr := os.ReadFile(composeFilePath)
		if readErr == nil {
			filtered, filterErr := compose.StripGPUDevices(content)
			if filterErr == nil {
				// Write filtered content to a temp file (0600 for security)
				tmpPath := filepath.Join(os.TempDir(), fmt.Sprintf("citadel-compose-%s.yml", serviceName))
				if writeErr := os.WriteFile(tmpPath, filtered, 0600); writeErr == nil {
					actualComposePath = tmpPath
					defer os.Remove(tmpPath)
					fmt.Println("   ℹ️  Running in CPU-only mode (GPU acceleration unavailable on this platform)")
				}
			}
		}
	}

	// Include the per-module least-privilege sandbox override when a sibling
	// <name>.sandbox.yml exists (written at install time for untrusted/Tier-2
	// modules). A no-op for every existing (non-sandboxed) service. The sibling is
	// derived from the ORIGINAL compose path, not actualComposePath -- on non-Linux
	// the latter may be a GPU-stripped temp file in a different directory.
	composeUpArgs := startServiceComposeArgs(composeFilePath, actualComposePath, rt.EngineBin)
	if recreateRunning {
		// Recreate the still-running container in place. Graceful (compose
		// stops then recreates) and on the sanctioned
		// compose path -- unlike a bare `docker rm -f`, which SIGKILLs a live
		// engine and bypasses compose's stop.
		composeUpArgs = append(composeUpArgs, "--force-recreate")
	}
	args := rt.ComposeArgs(composeUpArgs...)
	composeCmd := exec.Command(rt.Bin, args...)
	// Supply the citadel-owned host ports so compose files that defer their host
	// publish to ${CITADEL_*_HOST_PORT:?...} (llamacpp/vllm/extraction/diffusers)
	// resolve. Without this, the :? guard added in #410 makes `docker compose up`
	// fail at this boot-path site (only the SERVICE_START job handler injected it
	// before). Mirrors internal/jobs.ServiceHandler.composeEnv (#426). Also append
	// the #1023 CITADEL_<SVC>_BIND entry so the compose bind-hatch substitution
	// resolves to the operator's chosen interface (empty bindEnv -> compose
	// default). Normalize the #1209 OLLAMA_MAX_LOADED_MODELS entry last so a
	// manifest value wins over inherited shell/.env values; nil becomes explicit
	// empty, which preserves Ollama's automatic policy while blocking fallback.
	composeCmd.Env = composeProcessEnv
	output, err := composeCmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s compose failed: %s", rt.Bin, composeFailureMessage(serviceName, output))
	}
	for _, notify := range launched {
		if notify != nil {
			notify()
		}
	}
	startOllamaPreload(serviceName, manifestSvc)
	return nil
}

// managedContainerRestartCountRising checks a brief running state against a
// second inspect. A stable nonzero restart count is not a restart loop.
func managedContainerRestartCountRising(engineBin, containerName string) bool {
	inspect := func() (int, error) {
		out, err := exec.Command(engineBin, "inspect", "--format", "{{.RestartCount}}", containerName).Output()
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(strings.TrimSpace(string(out)))
	}
	first, err := inspect()
	if err != nil {
		return false
	}
	time.Sleep(time.Second)
	second, err := inspect()
	return err == nil && second > first
}

type cudaServiceUnavailableError struct{ reason string }

func (e *cudaServiceUnavailableError) Error() string { return "cannot start " + e.reason }

// gpuStartRefusal is the one GPU check every start path in cmd makes: no NVIDIA
// GPU at all, then a GPU of the wrong compute capability.
func gpuStartRefusal(name string, gpuCount func() int) string {
	if reason := svcports.CUDAStartRefusal(name, runtime.GOOS, gpuCount); reason != "" {
		return reason
	}
	return svcports.ComputeCapStartRefusal(name, gpuComputeCapsFn)
}

// Admission is shared by the CLI, boot and Control Center paths. A validated
// adopted record permits observation, not a competing managed launch; detached
// or malformed records refuse. Unknown hardware never becomes proven absence.
func serviceStartAdmissionForHost(serviceName string, probe func() int, adopt func(string) (string, bool)) (bool, error) {
	reason := gpuStartRefusal(serviceName, probe)
	if _, allow := status.AdoptableExternalEnginePort(serviceName); allow && composeProjectOverride() == "" {
		record, err := externalengine.Load(network.GetNodeConfigDir())
		if err != nil {
			return false, fmt.Errorf("cannot inspect external vllm ownership: %w", err)
		}
		if record != nil && record.Mode == "detached" {
			return false, fmt.Errorf("cannot start managed vllm: external detached ownership record exists")
		}
		if reason != "" || record != nil {
			service, _ := manifestServiceFor(serviceName)
			if _, err := serviceBindEnvMap(serviceName, service.Bind); err != nil {
				return false, fmt.Errorf("cannot start %s: %w", serviceName, err)
			}
			if adopt != nil {
				if msg, ok := adopt(serviceName); ok {
					fmt.Printf("   ✅ %s; not launching a citadel container\n", msg)
					return true, nil
				}
			}
			if record != nil {
				return false, fmt.Errorf("cannot start managed vllm: adopted external engine is not serving")
			}
		}
	}
	if reason != "" {
		return false, &cudaServiceUnavailableError{reason: reason}
	}
	return false, nil
}

// Explicit Start/Restart may clear an existing stopped marker after successful
// adoption. Never create a managed manifest or compose just to observe an engine.
// Caller holds the existing pointer and reservation guards.
func clearAdoptedServiceStoppedMarker(configDir, name string) error {
	manifest, err := readManifestAt(configDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, service := range manifest.Services {
		if service.Name == name && service.DesiredStatus == "stopped" {
			return setServiceDesiredStatus(configDir, name, "")
		}
	}
	return nil
}

// Only observe the shared adoption endpoint for the canonical, non-isolated
// target, retaining the same allowlist and managed-container ownership check.
func adoptExternalEngineForStart(serviceName string) (string, bool) {
	return adoptExternalEngineForStartWithProbe(serviceName, externalengine.Probe)
}

func adoptExternalEngineForStartWithProbe(serviceName string, probe func(context.Context, externalengine.Endpoint, string) error) (string, bool) {
	if composeProjectOverride() != "" {
		return "", false
	}
	if _, ok := status.AdoptableExternalEnginePort(serviceName); !ok {
		return "", false
	}
	record, err := externalengine.Load(network.GetNodeConfigDir())
	if err != nil {
		return "", false
	}
	if record != nil {
		if record.Mode != "adopted" || probe == nil || probe(context.Background(), record.Endpoint, record.Model) != nil {
			return "", false
		}
		return "Adopted external vllm is already serving", true
	}
	rt := catalog.SelectContainerRuntime()
	_, err = exec.LookPath(rt.EngineBin)
	return maybeAdoptExternalEngineOnStart(context.Background(), serviceName, err == nil,
		func() bool { return managedContainerRunningForStart(rt.EngineBin, "citadel-"+serviceName) },
		status.OpenAICompatServing)
}

func refuseManagedVLLMStart(serviceName string) error {
	if composeProjectOverride() != "" {
		return nil
	}
	return refuseManagedVLLMWhileExternal(serviceName, network.GetNodeConfigDir())
}

// refuseManagedVLLMWhileExternal keeps the explicit ownership record
// authoritative across every managed start path (boot, local CLI, and desired
// state). A detached record is an intentional tombstone, not permission to
// launch a competing Citadel-managed container.
func refuseManagedVLLMWhileExternal(serviceName, configDir string) error {
	if serviceName != "vllm" {
		return nil
	}
	c, err := externalengine.LoadPersisted(configDir)
	if err != nil {
		return fmt.Errorf("cannot inspect external vllm ownership: %w", err)
	}
	if c != nil {
		return fmt.Errorf("cannot start managed vllm: external %s ownership record exists", c.Mode)
	}
	return nil
}

// maybeAdoptExternalEngineOnStart is the aceteam-ai/citadel-cli#1081/#1084
// adoption decision for the boot-time / `citadel run` startService path. It
// returns a human-readable adoption message (and true) when startService should
// SKIP launching serviceName's container because an external OpenAI-compat engine
// is already serving on its citadel-resolved host port -- INCLUDING on a box with
// no container runtime at all (the RM-01, #1084); otherwise ("", false) and
// startService launches (or, runtime-less with nothing external, fails loudly at
// its own preflight below).
//
// Pure and seam-injected (runtimeAvailable, ourContainerRunning, servingCheck)
// so the decision is unit-testable without a container runtime or a live engine.
// Adopt iff: serviceName is on the adoption allowlist (AdoptableExternalEnginePort
// -- vLLM today), our own managed container is not running, and an OpenAI-compat
// engine answers there. The #1084 change from #1083: an UNAVAILABLE runtime no
// longer short-circuits before the probe -- a box with no container runtime
// cannot be running our container, so ownership is only consulted (and can only
// decline) when the runtime IS available. This mirrors serviceStart's
// adoptedExternalEngine gate exactly.
func maybeAdoptExternalEngineOnStart(
	ctx context.Context,
	serviceName string,
	runtimeAvailable bool,
	ourContainerRunning func() bool,
	servingCheck func(ctx context.Context, engineType string, port int) ([]string, bool),
) (string, bool) {
	port, ok := status.AdoptableExternalEnginePort(serviceName)
	if !ok {
		return "", false
	}
	// Consult ownership ONLY when the runtime is reachable: a determinably-running
	// citadel container on this port is ours, not adoption. When the runtime is
	// unavailable, our container cannot be running, so skip straight to the probe
	// (short-circuit && never calls ourContainerRunning). #1084.
	if runtimeAvailable && ourContainerRunning() {
		return "", false
	}
	models, serving := servingCheck(ctx, serviceName, port)
	if !serving {
		return "", false
	}
	msg := fmt.Sprintf("Adopted external %s already serving on :%d", serviceName, port)
	if len(models) > 0 {
		msg = fmt.Sprintf("%s serving %s", msg, strings.Join(models, ", "))
	}
	return msg, true
}

// managedContainerRunningForStart reports whether citadel's own managed container
// (containerName) is currently running under engineBin. Used only as the
// ourContainerRunning gate for #1081 adoption; an inspect error (container absent
// or daemon unreachable) reads as "not running" so the port probe decides.
func managedContainerRunningForStart(engineBin, containerName string) bool {
	out, err := exec.Command(engineBin, "inspect", "--format", "{{.State.Status}}", containerName).Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "running"
}

// startServiceComposeArgs builds the compose args for `... up -d` (everything
// after the runtime's ComposePrefix, e.g. "compose"), including the
// --node-dir project-scoping (composeArgsWithProject, citadel#856). Pure and
// separated from startService so the argv contract -- -p present/absent, and
// its exact position relative to -f/up/-d -- is unit-testable without
// invoking docker (see TestStartServiceComposeArgs*).
//
// engineBin is the resolved container runtime binary (docker/podman): a catalog
// module's GPU device-reservation override (<name>.gpu.yml, aceteam-ai/
// citadel-cli#1245) is layered as a second `-f` on docker only -- see
// catalog.GPUDeviceOverrideFileArg for why Podman is a follow-up. A no-op for
// every service that ships no .gpu.yml override.
func startServiceComposeArgs(composeFilePath, actualComposePath, engineBin string) []string {
	args := composeFileArgs(composeFilePath, actualComposePath)
	args = append(args, gpuDeviceOverrideArgsFor(composeFilePath, engineBin)...)
	args = append(args, "up", "-d")
	return composeArgsWithProject(args)
}

// gpuDeviceOverrideArgsFor resolves the ["-f", <name>.gpu.yml] argument for the
// service whose compose is at composePath, delegating the docker-vs-podman
// decision to catalog.GPUDeviceOverrideFileArg. Mirrors sandboxOverridePathFor's
// path derivation (dir + name without extension).
func gpuDeviceOverrideArgsFor(composePath, engineBin string) []string {
	dir := filepath.Dir(composePath)
	base := filepath.Base(composePath)
	name := strings.TrimSuffix(base, filepath.Ext(base))
	return catalog.GPUDeviceOverrideFileArg(dir, name, engineBin)
}

// composeFailureMessage formats a `docker compose up` failure, appending a
// recovery hint when the failure is the guarded ${CITADEL_*_HOST_PORT:?...}
// interpolation error (citadel#854): several embedded compose files
// (vllm/llamacpp/extraction/diffusers/bonsai) refuse to interpolate without a
// citadel-injected env var, so a hand-run 'docker compose up' outside citadel
// fails with exactly this message. citadel's own start paths (this function,
// and everything that funnels through it -- 'citadel run', 'citadel module
// start/restart', MODULE_SET) already supply these vars via composeEnv(); the
// hint redirects an operator who hit this from a manual docker invocation
// back to the supported path instead of hand-crafting the missing var.
func composeFailureMessage(serviceName string, output []byte) string {
	msg := strings.TrimSpace(string(output))
	switch {
	case strings.Contains(msg, "citadel must supply"):
		return fmt.Sprintf(
			"%s\n   Hint: this compose file needs a citadel-injected env var (e.g. a host port) that a "+
				"hand-run 'docker compose' does not supply. Use 'citadel module start %s' (or 'citadel run "+
				"%s') instead -- citadel supplies these automatically.",
			msg, serviceName, serviceName)

	// citadel#856 review: under --node-dir/CITADEL_NODE_DIR, `up` is
	// project-scoped (composeArgsWithProject) specifically so a container_name
	// collision with a DIFFERENT node's real container fails LOUDLY here
	// instead of silently reusing/destroying it. Name the cause instead of
	// leaking docker's raw "already in use by container ..." text, which reads
	// like an ordinary bug report rather than "you are about to collide with
	// another node's container."
	case composeProjectOverride() != "" && strings.Contains(strings.ToLower(msg), "already in use"):
		return fmt.Sprintf(
			"%s\n   Hint: container `citadel-%s` is owned by another compose project on this Docker "+
				"daemon -- almost certainly a DIFFERENT node's real container, since this node is running "+
				"under --node-dir/CITADEL_NODE_DIR (which gives it a distinct manifest but NOT a distinct "+
				"container name; every embedded compose file pins container_name globally). This is the "+
				"SAFE failure direction: refusing rather than silently reusing or removing that container. "+
				"See CLAUDE.md's \"--node-dir\" section.",
			msg, serviceName)

	default:
		return msg
	}
}

// composeFileArgs returns the ordered "-f <file>" arguments for a docker compose
// invocation: the base compose, followed by the per-module least-privilege
// sandbox override (<name>.sandbox.yml) when that sibling file exists. The
// sandbox sibling is resolved from origComposePath (the installed compose, whose
// directory holds the override), while the base file passed to docker is
// actualComposePath (which may be a platform-stripped temp copy). When no
// override exists, only the base file is returned -- additive and a no-op for
// every pre-sandbox service.
//
// Deliberately does NOT apply the citadel#831 RAM ceiling override
// (internal/jobs.applyRAMIsolation's `<name>.ram.yml`), even though
// catalog.ExistingGPURAMOverride exists and would resolve it: this boot-time
// path has no per-call access to CITADEL_RESOURCE_ISOLATION, so a file left
// over from an earlier opted-in job-driven run would keep applying here even
// after an operator turns the flag back off, silently defeating the opt-out.
// The job-driven SERVICE_START path is the one this mechanism targets; if you
// add the override here, thread the flag check through first.
func composeFileArgs(origComposePath, actualComposePath string) []string {
	args := []string{"-f", actualComposePath}
	if override := sandboxOverridePathFor(origComposePath); override != "" {
		args = append(args, "-f", override)
	}
	// Pass the install-time config env (<name>.env) explicitly: docker compose
	// only auto-loads a file literally named ".env", so without this every
	// ${VAR:?...}-guarded catalog service (claudecode, livekit) fails compose
	// interpolation despite its config sitting right next to the compose file.
	args = append(args, compose.EnvFileArgs(origComposePath)...)
	return args
}

// composeServiceStateFrom resolves the run state of a manifest service from an
// already-captured `docker compose ps --format json` output.
//
// The raw output is PROJECT-wide, not file-wide: citadel passes no `-p` (#528)
// and every service compose file shares the default project (the services
// directory basename), so `-f vllm.yml ps` also lists bonsai, kokoro and every
// other citadel container. Reading containers[0] out of that is what made
// `citadel status --json` report container-less services as running (#692).
// internal/compose.ResolveServiceState narrows the output to the services this
// compose file declares, and falls back to a native-serving probe so a service
// running outside docker (ollama under systemd on port 11434) is not misreported
// as stopped in the opposite direction.
func composeServiceStateFrom(psOutput []byte, composePath, serviceName string) compose.ServiceState {
	return compose.ResolveServiceState(
		psOutput,
		compose.DeclaredServices(composePath),
		func() bool { return services.IsNativeServiceServing(serviceName) },
	)
}

// composeServiceState runs `docker compose ps` for a manifest service and
// resolves its run state. See composeServiceStateFrom for why the raw output
// cannot be read directly.
func composeServiceState(composePath, serviceName string) (compose.ServiceState, error) {
	psArgs := append(composeFileArgs(composePath, composePath), "ps", "--format", "json")
	output, err := composeCommand(psArgs...).Output()
	if err != nil {
		return compose.ServiceState{}, err
	}
	return composeServiceStateFrom(output, composePath, serviceName), nil
}

// sandboxOverridePathFor returns the path of the sandbox override that sits next
// to a service's compose file (<dir>/<name>.sandbox.yml), or "" if it does not
// exist. The compose file is "<name>.yml"; the override shares the same <name>.
// Delegates to catalog.ExistingSandboxOverride (the single source of truth for
// the override filename).
func sandboxOverridePathFor(composePath string) string {
	dir := filepath.Dir(composePath)
	base := filepath.Base(composePath)
	name := strings.TrimSuffix(base, filepath.Ext(base))
	return catalog.ExistingSandboxOverride(dir, name)
}

// determineServiceType decides whether to use native or docker for a service.
func determineServiceType(service Service) services.ServiceType {
	// If explicitly set in manifest, use that
	if service.Type == "native" {
		return services.ServiceTypeNative
	}
	if service.Type == "docker" {
		return services.ServiceTypeDocker
	}

	// Auto-detect: prefer native if available
	if services.IsNativeAvailable(service.Name) {
		return services.ServiceTypeNative
	}

	// On macOS, strongly prefer native for Ollama (Docker has issues)
	if runtime.GOOS == "darwin" && service.Name == "ollama" {
		// Check if Ollama is installed via Homebrew or app
		if _, err := exec.LookPath("ollama"); err == nil {
			return services.ServiceTypeNative
		}
		// Suggest installing native Ollama
		fmt.Println("   ℹ️  Tip: Install native Ollama for best performance on macOS:")
		fmt.Println("      brew install ollama")
		fmt.Println("      or download from https://ollama.com/download")
	}

	// Fall back to docker
	return services.ServiceTypeDocker
}

// macServiceWarning returns a warning message for services that have known issues on macOS.
func macServiceWarning(serviceName string) string {
	if runtime.GOOS != "darwin" {
		return ""
	}

	switch serviceName {
	case "vllm":
		return "vLLM requires NVIDIA GPU (Linux only). Consider using Ollama on macOS."
	case "sglang":
		return "SGLang requires NVIDIA GPU (Linux only). Consider using Ollama on macOS."
	case "llamacpp":
		return "llama.cpp Docker may have limited performance on macOS. Consider native installation."
	default:
		return ""
	}
}

// startNativeService starts a service using its native binary.
func startNativeService(serviceName, configDir string) error {
	_, err := startNativeServiceWithOwnership(serviceName, configDir)
	return err
}

// A successful already-serving shortcut does not transfer process ownership to
// the caller. Report a launch only after our new process becomes ready.
func startNativeServiceWithOwnership(serviceName, configDir string) (launched bool, retErr error) {
	// Check if it is already SERVING, not merely that a matching process exists
	// (issue #649). A dead engine with a lingering process match used to take
	// this branch and report success, leaving the node advertising an engine
	// that answered nothing.
	if services.IsNativeServiceServing(serviceName) {
		fmt.Printf("   ✅ Service %s is already running.\n", serviceName)
		return false, nil
	}

	// A native engine with a gpu block goes through GPU admission like a
	// container does.
	manifestSvc, _ := manifestServiceFor(serviceName)
	gpuStart, admitErr := beginGPUStart(configDir, serviceName, manifestSvc, false)
	if admitErr != nil {
		return false, admitErr
	}
	defer func() { retErr = gpuStart.Finish(retErr) }()

	// Get log directory
	homeDir, err := platform.HomeDir("")
	if err != nil {
		return false, fmt.Errorf("could not find home directory: %w", err)
	}
	logDir := filepath.Join(homeDir, "citadel-node", "logs")

	// Start the service
	process, err := services.StartNativeService(serviceName, logDir)
	if err != nil {
		return false, err
	}

	// Wait for service to be ready (max 30 seconds)
	fmt.Printf("   ⏳ Waiting for %s to be ready...\n", serviceName)
	if err := services.WaitForServiceReady(serviceName, 30*time.Second); err != nil {
		// Try to stop the process if it failed to become ready
		if process.Cmd.Process != nil {
			process.Cmd.Process.Kill()
		}
		return false, err
	}

	return true, nil
}
