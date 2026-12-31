package catalog

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// RuntimeOverrideEnv is the environment variable that forces a container
// runtime, bypassing auto-detection. Valid values: "docker", "podman". The
// root command's --runtime flag sets it. An unrecognized value is ignored
// (auto-detection proceeds) and reported via ContainerRuntime.FallbackReason.
const RuntimeOverrideEnv = "CITADEL_CONTAINER_RUNTIME"

// ContainerRuntime describes the container runtime (and its compose front-end)
// that Citadel should drive for module containers. Module containment (#348)
// prefers podman rootless over docker where available: podman is largely
// CLI-compatible with docker, but its compose front-end differs (the `podman
// compose` subcommand vs the separate `podman-compose` binary vs docker's
// `docker compose`). Callers therefore must not hardcode the binary or the
// compose prefix; they resolve a ContainerRuntime once and build commands from
// it.
type ContainerRuntime struct {
	// EngineBin is the engine CLI binary (always "docker" or "podman") used for
	// plain engine sub-commands such as `inspect`, `rm`, `ps`. It is NEVER
	// "podman-compose": that wrapper is a compose front-end, not an engine CLI,
	// and does not accept `inspect`/`rm`. Use EngineBin for engine sub-commands
	// and Bin (+ComposePrefix) for compose invocations.
	EngineBin string
	// Bin is the binary to exec for a COMPOSE invocation (e.g. "docker",
	// "podman", or "podman-compose"). Combined with ComposePrefix it forms the
	// compose command.
	Bin string
	// ComposePrefix is the argument prefix that selects the compose front-end for
	// Bin. For docker / podman-with-subcommand it is ["compose"]; for the separate
	// `podman-compose` binary it is empty (Bin is "podman-compose").
	ComposePrefix []string
	// Rootless reports whether this runtime runs rootless by default (podman).
	// Informational: callers may surface it; it does not change argument
	// construction.
	Rootless bool
	// FallbackReason explains why selection could not honor the preferred
	// runtime and downgraded to another one -- e.g. podman is installed but its
	// API socket is not listening (#636). Empty when the preferred runtime was
	// selected outright. SelectContainerRuntime logs it once per process.
	FallbackReason string
}

// Label returns a short human-readable description of the selected runtime for
// operator-facing logging (e.g. "podman (rootless)" or "docker").
func (rt ContainerRuntime) Label() string {
	name := rt.EngineBin
	if name == "" {
		name = rt.Bin
	}
	if rt.Rootless {
		return name + " (rootless)"
	}
	return name
}

// IsPodman reports whether the container engine is podman.
func (rt ContainerRuntime) IsPodman() bool { return rt.engineBin() == "podman" }

// ComposeArgs returns the full argument list for a compose invocation on this
// runtime: the compose prefix followed by the caller's compose args. The binary
// to exec is rt.Bin.
func (rt ContainerRuntime) ComposeArgs(args ...string) []string {
	out := make([]string, 0, len(rt.ComposePrefix)+len(args))
	out = append(out, rt.ComposePrefix...)
	return append(out, args...)
}

// GPUArgs translates a Docker-compatible GPU request into engine-specific run
// arguments. Docker retains its --gpus syntax. Podman consumes NVIDIA CDI
// device names and therefore receives one --device argument per selector.
// Unsupported or ambiguous Podman requests fail closed instead of starting a
// container without the requested GPU isolation.
func (rt ContainerRuntime) GPUArgs(spec string) ([]string, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	if rt.engineBin() != "podman" {
		return []string{"--gpus", spec}, nil
	}

	selectors, err := podmanGPUSelectors(spec)
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, len(selectors)*2)
	for _, selector := range selectors {
		args = append(args, "--device", "nvidia.com/gpu="+selector)
	}
	return args, nil
}

// PreflightLimitControllers refuses a rootless Podman launch when the caller
// requested limits that the systemd user service cannot actually enforce.
// Docker and rootful runtimes retain their existing behavior.
func (rt ContainerRuntime) PreflightLimitControllers(required ...string) error {
	if rt.engineBin() != "podman" || !rt.Rootless || len(required) == 0 {
		return nil
	}
	health := platform.CheckRootlessCgroupDelegation(required)
	if health.OK {
		return nil
	}
	if health.Hint != "" {
		return fmt.Errorf("%s (%s)", health.String(), health.Hint)
	}
	return fmt.Errorf("%s", health.String())
}

func podmanGPUSelectors(spec string) ([]string, error) {
	selectorSpec := strings.TrimSpace(spec)
	if strings.HasPrefix(selectorSpec, "device=") {
		selectorSpec = strings.TrimSpace(strings.TrimPrefix(selectorSpec, "device="))
	}
	if count, err := strconv.Atoi(selectorSpec); err == nil {
		if count <= 0 {
			return nil, fmt.Errorf("GPU count must be positive")
		}
		selectors := make([]string, count)
		for i := range selectors {
			selectors[i] = strconv.Itoa(i)
		}
		return selectors, nil
	}

	parts := strings.Split(selectorSpec, ",")
	selectors := make([]string, 0, len(parts))
	for _, part := range parts {
		selector := strings.TrimSpace(part)
		if !validGPUSelector(selector) {
			return nil, fmt.Errorf("unsupported Podman GPU selector %q", spec)
		}
		selectors = append(selectors, selector)
	}
	if len(selectors) == 0 {
		return nil, fmt.Errorf("GPU selector is empty")
	}
	return selectors, nil
}

func validGPUSelector(selector string) bool {
	if selector == "" {
		return false
	}
	for _, r := range selector {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("._:-", r) {
			continue
		}
		return false
	}
	return true
}

// engineBin returns the engine CLI binary for a plain sub-command, defaulting to
// "docker" when unset (matching the pre-seam behavior of the many call sites
// that hardcoded "docker"). SelectContainerRuntime never returns an empty
// EngineBin, so this default only matters for a zero-value ContainerRuntime.
func (rt ContainerRuntime) engineBin() string {
	if rt.EngineBin != "" {
		return rt.EngineBin
	}
	return "docker"
}

// composeBin returns the binary to exec for a compose invocation, defaulting to
// "docker" when unset.
func (rt ContainerRuntime) composeBin() string {
	if rt.Bin != "" {
		return rt.Bin
	}
	return "docker"
}

// EngineCommand builds an *unrun* *exec.Cmd for a plain engine sub-command
// (inspect / rm / ps / info / run / exec / pull / stop / start / pause / ...)
// against this runtime's engine binary. It is the single seam through which
// engine execs are constructed: callers must not build exec.Command("docker",
// ...) / exec.Command("podman", ...) directly (enforced by the guard test in
// runtime_guard_test.go).
//
// It returns the command WITHOUT running it, so the caller keeps its exact
// wiring (.Output() / .Run() / .CombinedOutput() / Stdout / Stderr / Env / Dir).
// Use EngineCommand where the pre-seam site used exec.Command (no context);
// EngineCommandContext where it used exec.CommandContext. The two differ
// observably (kill-on-cancel), so a converted site must preserve which it used.
func (rt ContainerRuntime) EngineCommand(args ...string) *exec.Cmd {
	return exec.Command(rt.engineBin(), args...)
}

// EngineCommandContext is EngineCommand bound to ctx (kill-on-cancel).
func (rt ContainerRuntime) EngineCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, rt.engineBin(), args...)
}

// ComposeCommand builds an *unrun* *exec.Cmd for a compose invocation on this
// runtime: rt.Bin exec'd with rt.ComposeArgs(args...). The caller passes the
// compose args WITHOUT the leading "compose" — the ComposePrefix supplies the
// correct front-end selector for docker vs `podman compose` vs `podman-compose`.
//
// This applies NO project-name override. The #856 --node-dir project scoping
// lives in cmd/service.go's composeCommandFor wrapper; routing a raw compose
// site (e.g. an internal/jobs handler) through that wrapper instead of this
// method would silently add the override and change behavior.
func (rt ContainerRuntime) ComposeCommand(args ...string) *exec.Cmd {
	return exec.Command(rt.composeBin(), rt.ComposeArgs(args...)...)
}

// ComposeCommandContext is ComposeCommand bound to ctx (kill-on-cancel).
func (rt ContainerRuntime) ComposeCommandContext(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, rt.composeBin(), rt.ComposeArgs(args...)...)
}

// The following named helpers are thin, ctx-taking wrappers over EngineCommand
// for the sub-commands the ContainerRuntime seam issue (citadel-cli#1041)
// enumerates. They exist for NEW callers and for readability; existing sites
// that used exec.Command (no ctx) should convert to EngineCommand rather than be
// forced into a ctx-taking wrapper, which would change Command→CommandContext.
// Each prepends its sub-command to the caller's args.

// Run builds `<engine> run <args...>`.
func (rt ContainerRuntime) Run(ctx context.Context, args ...string) *exec.Cmd {
	return rt.EngineCommandContext(ctx, append([]string{"run"}, args...)...)
}

// Exec builds `<engine> exec <args...>`.
func (rt ContainerRuntime) Exec(ctx context.Context, args ...string) *exec.Cmd {
	return rt.EngineCommandContext(ctx, append([]string{"exec"}, args...)...)
}

// Info builds `<engine> info <args...>`.
func (rt ContainerRuntime) Info(ctx context.Context, args ...string) *exec.Cmd {
	return rt.EngineCommandContext(ctx, append([]string{"info"}, args...)...)
}

// ImagePull builds `<engine> pull <args...>`.
func (rt ContainerRuntime) ImagePull(ctx context.Context, args ...string) *exec.Cmd {
	return rt.EngineCommandContext(ctx, append([]string{"pull"}, args...)...)
}

// Volume builds `<engine> volume <args...>`.
func (rt ContainerRuntime) Volume(ctx context.Context, args ...string) *exec.Cmd {
	return rt.EngineCommandContext(ctx, append([]string{"volume"}, args...)...)
}

// PodCreate builds `<engine> pod create <args...>` (podman pods; docker has no
// pods, so this is a forward-looking helper for the rootless-podman work).
func (rt ContainerRuntime) PodCreate(ctx context.Context, args ...string) *exec.Cmd {
	return rt.EngineCommandContext(ctx, append([]string{"pod", "create"}, args...)...)
}

// PodStart builds `<engine> pod start <args...>`.
func (rt ContainerRuntime) PodStart(ctx context.Context, args ...string) *exec.Cmd {
	return rt.EngineCommandContext(ctx, append([]string{"pod", "start"}, args...)...)
}

// PodStop builds `<engine> pod stop <args...>`.
func (rt ContainerRuntime) PodStop(ctx context.Context, args ...string) *exec.Cmd {
	return rt.EngineCommandContext(ctx, append([]string{"pod", "stop"}, args...)...)
}

// runtimeProbes are the host probes the runtime selector depends on. They are an
// injectable seam so selectContainerRuntime is unit-testable without podman or
// docker installed.
type runtimeProbes struct {
	// lookPath reports whether a binary is resolvable on PATH (mirrors
	// exec.LookPath, returning only the boolean we need).
	lookPath func(bin string) bool
	// podmanComposeSubcmd reports whether `podman compose` (the built-in compose
	// subcommand) is usable, distinct from the separate `podman-compose` binary.
	podmanComposeSubcmd func() bool
	// podmanSocketLive reports whether podman's Docker-compatible API socket is
	// actually listening. This is NOT implied by podmanComposeSubcmd: `podman
	// compose version` succeeds by delegating to an external provider (usually
	// docker-compose) that is present on PATH, even when the socket it would
	// connect to is dead (#636).
	podmanSocketLive func() bool
	// override returns a forced runtime name ("docker"/"podman"), or "" to
	// auto-detect.
	override func() string
	// podmanMachineRunning reports whether a podman machine (the Linux VM
	// podman runs its containers in on macOS) is running. nil means podman
	// needs no machine on this OS (Linux), so the check is skipped.
	podmanMachineRunning func() bool
}

// defaultRuntimeProbes wires the probes to the real host.
func defaultRuntimeProbes() runtimeProbes {
	p := runtimeProbes{
		lookPath: func(bin string) bool {
			_, err := exec.LookPath(bin)
			return err == nil
		},
		podmanComposeSubcmd: hostPodmanComposeSubcmd,
		podmanSocketLive:    hostPodmanSocketLive,
		override:            func() string { return os.Getenv(RuntimeOverrideEnv) },
	}
	if runtime.GOOS == "darwin" {
		p.podmanMachineRunning = hostPodmanMachineRunning
	}
	return p
}

// PodmanMachineStoppedReason is the reason reported when podman is installed
// on macOS but no podman machine is running, so no podman command can reach
// an engine (citadel-cli#1905).
const PodmanMachineStoppedReason = "podman is installed but no podman machine is running (run `podman machine start`)"

// hostPodmanMachineRunning reports whether any podman machine is running.
// `podman machine list` reads local machine state only and does not need the
// VM. An error (no machine created, an old podman) counts as not running.
func hostPodmanMachineRunning() bool {
	if _, err := exec.LookPath("podman"); err != nil {
		return false
	}
	out, err := exec.Command("podman", "machine", "list", "--format", "{{.Running}}").Output()
	if err != nil {
		return false
	}
	return podmanMachineListRunning(string(out))
}

// podmanMachineListRunning parses `podman machine list --format {{.Running}}`
// output: one line per machine, "true" for a running one.
func podmanMachineListRunning(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "true" {
			return true
		}
	}
	return false
}

// hostPodmanComposeSubcmd reports whether `podman compose version` succeeds,
// i.e. the built-in compose subcommand is wired up on this host. A failure (or
// no podman) returns false so the caller falls back to the `podman-compose`
// binary.
func hostPodmanComposeSubcmd() bool {
	if _, err := exec.LookPath("podman"); err != nil {
		return false
	}
	// `podman compose version` is a cheap, side-effect-free probe of the compose
	// provider. It exits non-zero when no provider is configured.
	return exec.Command("podman", "compose", "version").Run() == nil
}

// hostPodmanSocketLive reports whether podman's Docker-compatible API socket is
// listening, which is what `podman compose` needs: it delegates to an external
// compose provider that speaks the Docker API over that socket.
//
// podman itself reports this, so we do not depend on systemd being the thing
// that manages the socket:
//
//	podman info --format {{.Host.RemoteSocket.Exists}}
//
// A node with podman installed but `podman.socket` inactive answers "false" --
// exactly the state that made every module fail with "Cannot connect to the
// Docker daemon at unix:///run/user/1000/podman/podman.sock" (#636).
func hostPodmanSocketLive() bool {
	if _, err := exec.LookPath("podman"); err != nil {
		return false
	}
	out, err := exec.Command("podman", "info", "--format", "{{.Host.RemoteSocket.Exists}}").Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

// warnOnce guards the fallback warning so repeatedly-called read paths (status,
// resmon, footprint) do not spam it.
var warnOnce sync.Once

// SelectContainerRuntime resolves the container runtime to drive module
// containers, preferring rootless podman over docker (#348). It uses the real
// host probes, and logs once if it had to fall back from the preferred runtime.
func SelectContainerRuntime() ContainerRuntime {
	rt := selectContainerRuntime(defaultRuntimeProbes())
	if rt.FallbackReason != "" {
		warnOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "warning: %s\n", rt.FallbackReason)
		})
	}
	return rt
}

// selectContainerRuntime is the pure core (probes injected) so the selection
// policy is table-testable without podman/docker installed.
//
// Policy, in order:
//  0. An explicit override (--runtime / CITADEL_CONTAINER_RUNTIME) wins outright.
//  1. podman present + `podman compose` usable + podman socket live -> podman
//     with the "compose" prefix (rootless).
//  2. podman present + `podman-compose` binary present -> podman-compose
//     (rootless), empty compose prefix. This wrapper drives the podman CLI
//     directly, so it does NOT need the API socket.
//  3. podman present, no usable compose front-end (or a compose subcommand whose
//     socket is dead) -> docker, with FallbackReason set.
//  4. podman absent -> docker.
//
// On macOS podman runs its containers in a podman machine (a Linux VM). Before
// steps 1 to 3, a podman whose machine is stopped cannot run anything, so the
// selection reports PodmanMachineStoppedReason: docker when it is installed,
// otherwise podman itself, so the engine error that follows carries the reason
// rather than a misleading "docker not found" (citadel-cli#1905).
//
// When neither runtime is present we still return docker: the existing start
// path already surfaces a clear docker-not-found error, and returning a concrete
// runtime keeps callers simple. Selection never fails.
func selectContainerRuntime(p runtimeProbes) ContainerRuntime {
	docker := ContainerRuntime{EngineBin: "docker", Bin: "docker", ComposePrefix: []string{"compose"}}
	podmanCompose := ContainerRuntime{EngineBin: "podman", Bin: "podman", ComposePrefix: []string{"compose"}, Rootless: true}
	// Compose runs via the podman-compose wrapper, but engine sub-commands
	// (inspect/rm) must still go to the podman CLI itself.
	podmanWrapper := ContainerRuntime{EngineBin: "podman", Bin: "podman-compose", ComposePrefix: nil, Rootless: true}

	var invalidOverride string
	switch strings.ToLower(strings.TrimSpace(p.override())) {
	case "docker":
		return docker
	case "podman":
		// Forced: honor the operator's choice and pick the best available
		// front-end. If neither is usable we still return podman so the failure
		// is loud and attributable, rather than silently running docker.
		if !p.podmanComposeSubcmd() && p.lookPath("podman-compose") {
			return podmanWrapper
		}
		return podmanCompose
	case "":
		// auto-detect
	default:
		invalidOverride = fmt.Sprintf("ignoring unrecognized %s=%q (expected \"docker\" or \"podman\"); auto-detecting instead",
			RuntimeOverrideEnv, p.override())
	}

	withReason := func(rt ContainerRuntime, reason string) ContainerRuntime {
		switch {
		case invalidOverride != "" && reason != "":
			rt.FallbackReason = invalidOverride + "; " + reason
		case invalidOverride != "":
			rt.FallbackReason = invalidOverride
		default:
			rt.FallbackReason = reason
		}
		return rt
	}

	if !p.lookPath("podman") {
		return withReason(docker, "")
	}
	if p.podmanMachineRunning != nil && !p.podmanMachineRunning() {
		if p.lookPath("docker") {
			return withReason(docker, PodmanMachineStoppedReason+"; falling back to docker")
		}
		return withReason(podmanCompose, PodmanMachineStoppedReason)
	}
	if p.podmanComposeSubcmd() {
		if p.podmanSocketLive() {
			return withReason(podmanCompose, "")
		}
		// `podman compose` exists but its API socket is dead, so every compose
		// call would fail against a socket nobody is listening on. The
		// podman-compose wrapper talks to the podman CLI directly and still
		// works, so prefer it before giving up on podman entirely.
		if p.lookPath("podman-compose") {
			return withReason(podmanWrapper, "")
		}
		return withReason(docker, "podman is preferred on this node but its API socket is not responding "+
			"(start podman.socket, or pass --runtime=podman to force it); falling back to docker")
	}
	if p.lookPath("podman-compose") {
		return withReason(podmanWrapper, "")
	}
	// podman present but no compose front-end: docker can still drive the compose
	// file, so prefer it over failing.
	return withReason(docker, "")
}
