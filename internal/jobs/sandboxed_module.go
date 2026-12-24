// internal/jobs/sandboxed_module.go
//
// Node-side plumbing for the generic sandboxed-module runtime
// (aceteam-ai/citadel-cli#1288). The compose CONTRACT lives in
// services.RenderSandboxedModuleCompose (a leaf, pure); this file adds the
// pieces that need the container-runtime seam (internal/catalog) and the job
// lifecycle (internal/jobs):
//
//   - ErrSandboxedModuleUnavailable: the typed, terminal dispatch-refusal error
//     a consumer returns when the runtime (or the module's image) is missing,
//     mirroring jobs.ErrFilesDisabled / jobs.ErrReceiptSigningUnavailable. The
//     worker runner treats it as terminal (no retry) -- see runner.go.
//   - ProbeSandboxedRuntime / EnsureSandboxedModuleAvailable: the startup/dispatch
//     availability probe. ONE decision feeds both the heartbeat capability
//     (cmd wires it into the status collector) and the dispatch guard, so they
//     can never disagree.
//   - SandboxedModuleCapabilities: the #1287 JobCapabilities PRESET a sandboxed
//     helper handler DECLARES (heavy lane + long deadline + cooperative cancel),
//     so the resource posture composes with the generic lifecycle contract
//     instead of a runner-side allowlist.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/services"
)

// ErrSandboxedModuleUnavailable is the terminal, typed refusal for a job that
// needs a sandboxed helper module this node cannot run: no container runtime
// that can enforce the profile's cgroup limits, the runtime is unreachable, or
// the module's image is not present locally. A sandboxed module runs with NO
// network and therefore cannot pull its own image, so a missing image is
// terminal: a retry cannot fix it. The JSON body matches the shape of the other
// node-permission sentinels so the control plane renders a consistent reason.
var ErrSandboxedModuleUnavailable = errors.New(`{"reason":"sandboxed_module_unavailable","message":"This node cannot run the required sandboxed helper module. Either no container runtime can enforce the sandbox cgroup limits (rootless Podman needs cpu/memory/pids controller delegation; run 'citadel doctor'), the runtime is not reachable, or the module image is not present locally. A sandboxed module runs with no network and cannot pull its own image -- pre-pull it on the node, then retry."}`)

// sandboxHostExposedError is the dispatch refusal for a node whose own engines
// are published on all interfaces (citadel-cli#1293). A container on the
// sandbox's internal bridge can still reach the bridge gateway, which is this
// host, so a host service bound to 0.0.0.0 is reachable from the untrusted
// parser. It is the same terminal refusal as ErrSandboxedModuleUnavailable
// (errors.Is matches it, so the runner fails it on first delivery with reason
// sandboxed_module_unavailable), with a message that names the cause.
type sandboxHostExposedError struct {
	services []string
}

func (e *sandboxHostExposedError) Error() string {
	msg := "This node publishes an engine on all network interfaces (" + strings.Join(e.services, ", ") +
		"). A sandboxed helper module can reach the host through its network gateway, so it would reach that engine. " +
		"Set `bind: loopback` on those services in citadel.yaml (see 'citadel doctor'), restart them, then retry."
	body, _ := json.Marshal(map[string]string{"reason": "sandboxed_module_unavailable", "message": msg})
	return string(body)
}

func (e *sandboxHostExposedError) Is(target error) bool {
	return target == ErrSandboxedModuleUnavailable
}

// SandboxHostExposureFunc lists this node's own services that are published on
// all interfaces (empty when every one is loopback-only). An error means the
// answer is unknown.
type SandboxHostExposureFunc func() ([]string, error)

var (
	sandboxHostExposureMu  sync.RWMutex
	sandboxHostExposureSrc SandboxHostExposureFunc
)

// SetSandboxHostExposureSource installs the host-exposure check the dispatch
// guard consults. cmd wires it from the node manifest's bind resolution
// (services/bind.go). With no source installed the guard refuses: an unknown
// exposure is treated as exposed.
func SetSandboxHostExposureSource(f SandboxHostExposureFunc) {
	sandboxHostExposureMu.Lock()
	defer sandboxHostExposureMu.Unlock()
	sandboxHostExposureSrc = f
}

func currentSandboxHostExposure() ([]string, error) {
	sandboxHostExposureMu.RLock()
	f := sandboxHostExposureSrc
	sandboxHostExposureMu.RUnlock()
	if f == nil {
		return nil, errors.New("no host exposure source installed")
	}
	return f()
}

// SandboxedRuntimeStatus is the generic (per-NODE, not per-module) availability
// of the sandboxed runtime, reported on the heartbeat so a dispatcher routes
// sandboxed work only to capable nodes.
type SandboxedRuntimeStatus struct {
	// Available is true when a container runtime is selected, reachable, and can
	// enforce the profile's cgroup limits.
	Available bool
	// Reason explains a false Available (empty when Available is true).
	Reason string
}

// SandboxedModuleCapabilities is the generic #1287 lifecycle preset for a
// sandboxed helper handler (document extraction, OCR, media probing, archive
// unpacking). A handler for such a job type RETURNS this from its
// Capabilities()/DeclaredCapabilities so the runner routes it onto the heavy
// execution lane with the long watchdog tier and the cooperative mid-job cancel
// watch -- the same posture FILE_INDEX declares -- without any runner-side
// allowlist. A consumer that also meters the work (e.g. #1264's extractor)
// layers its own WorkActions/ReceiptOwner on top of these fields.
func SandboxedModuleCapabilities() JobCapabilities {
	return JobCapabilities{
		CooperativeCancel: true,
		Lane:              LaneHeavy,
		Deadline:          DeadlineLong,
	}
}

// sandboxRuntimeDeps are the injectable seams that let the probe be unit-tested
// without a real container runtime.
type sandboxRuntimeDeps struct {
	selectRuntime func() catalog.ContainerRuntime
	preflight     func(rt catalog.ContainerRuntime) error
	engineReady   func(ctx context.Context, rt catalog.ContainerRuntime) error
	imagePresent  func(ctx context.Context, rt catalog.ContainerRuntime, ref string) bool
	hostExposure  func() ([]string, error)
}

func defaultSandboxRuntimeDeps() sandboxRuntimeDeps {
	return sandboxRuntimeDeps{
		selectRuntime: catalog.SelectContainerRuntime,
		preflight: func(rt catalog.ContainerRuntime) error {
			// The profile always declares cpu/memory/pids limits; a rootless
			// Podman node that cannot enforce them must report unavailable rather
			// than silently run unlimited. Docker/rootful returns nil here.
			return rt.PreflightLimitControllers("cpu", "memory", "pids")
		},
		engineReady: func(ctx context.Context, rt catalog.ContainerRuntime) error {
			return rt.Info(ctx).Run()
		},
		imagePresent: func(ctx context.Context, rt catalog.ContainerRuntime, ref string) bool {
			return rt.EngineCommandContext(ctx, "image", "inspect", ref).Run() == nil
		},
		hostExposure: currentSandboxHostExposure,
	}
}

func probeSandboxedRuntime(ctx context.Context, d sandboxRuntimeDeps) SandboxedRuntimeStatus {
	rt := d.selectRuntime()
	if err := d.preflight(rt); err != nil {
		return SandboxedRuntimeStatus{Reason: "container runtime cannot enforce sandbox cgroup limits: " + err.Error()}
	}
	if err := d.engineReady(ctx, rt); err != nil {
		return SandboxedRuntimeStatus{Reason: "container runtime not reachable: " + err.Error()}
	}
	return SandboxedRuntimeStatus{Available: true}
}

// ProbeSandboxedRuntime reports whether this node can run ANY sandboxed module:
// a container runtime is selected, reachable, and able to enforce the profile's
// cgroup limits. It is the single generic signal the heartbeat advertises
// (cmd projects it into status.SandboxedModuleCapability) and the first half of
// the per-module dispatch guard below.
func ProbeSandboxedRuntime(ctx context.Context) SandboxedRuntimeStatus {
	return probeSandboxedRuntime(ctx, defaultSandboxRuntimeDeps())
}

// EnsureSandboxedModuleAvailable is the dispatch-time guard a handler calls
// before running a job on a sandboxed module. It returns
// ErrSandboxedModuleUnavailable (terminal, no retry) when the runtime is
// unavailable, the module's image is not present locally, OR one of this node's
// own engines is published on all interfaces (or that cannot be determined),
// since the module could reach it through the bridge gateway
// (citadel-cli#1293). On success the
// caller may render + start the profile via the runtime seam.
func EnsureSandboxedModuleAvailable(ctx context.Context, spec services.SandboxedModuleSpec) error {
	return ensureSandboxedModuleAvailable(ctx, spec, defaultSandboxRuntimeDeps())
}

func ensureSandboxedModuleAvailable(ctx context.Context, spec services.SandboxedModuleSpec, d sandboxRuntimeDeps) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	if st := probeSandboxedRuntime(ctx, d); !st.Available {
		return ErrSandboxedModuleUnavailable
	}
	rt := d.selectRuntime()
	if !d.imagePresent(ctx, rt, spec.Image) {
		return ErrSandboxedModuleUnavailable
	}
	if d.hostExposure == nil {
		return ErrSandboxedModuleUnavailable
	}
	exposed, err := d.hostExposure()
	if err != nil {
		return ErrSandboxedModuleUnavailable
	}
	if len(exposed) > 0 {
		return &sandboxHostExposedError{services: exposed}
	}
	return nil
}
