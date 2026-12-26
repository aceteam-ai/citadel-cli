// cmd/ci_runner_module.go
//
// The ci-runner native module adapter (D1): the desired-module row keyed
// ci-runner converges here instead of through the catalog. The module's
// "install" is recording the policy in the lockfile (stamped
// ManagedByDesiredState, so an explicit absent removes it); the worker's
// cirunner.Controller reads that record on every pass and converges slots
// over the handoff socket. Nothing here runs a container or needs root.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nodestate"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/reconcile"
	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
	fabricpb "github.com/aceteam-ai/fabric-protocol/gen/go/aceteam/fabric/v1"
)

// ciControllerPtr is the worker's controller, set by runWork. Module
// operations work without it (the controller reads the lockfile on its own
// pass); they only nudge it when it exists.
var ciControllerPtr atomic.Pointer[cirunner.Controller]

func ciController() *cirunner.Controller { return ciControllerPtr.Load() }

// ciProvisionStateFn is the provisioning probe; a seam so module-adapter tests
// do not depend on the host's accounts.
var ciProvisionStateFn = ciProvisionState

// isCIRunnerModule reports whether a module name or source is the native
// ci-runner module.
func isCIRunnerModule(nameOrSource string) bool {
	return cirunner.IsModuleSource(nameOrSource)
}

func ciStoppedMarkerPath() string {
	return filepath.Join(platform.ConfigDir(), "ci-runner.stopped")
}

func ciStopped() bool {
	_, err := os.Lstat(ciStoppedMarkerPath())
	return err == nil
}

func setCIStopped(stopped bool) error {
	path := ciStoppedMarkerPath()
	if !stopped {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("stopped\n"), 0o600)
}

// ciLockEntry returns the native module's lockfile entry, if any.
func ciLockEntry() (catalog.LockEntry, bool, error) {
	lf, err := catalog.LoadLockfile()
	if err != nil {
		return catalog.LockEntry{}, false, err
	}
	if lf == nil {
		return catalog.LockEntry{}, false, nil
	}
	for _, e := range lf.Modules {
		if e.Name == cirunner.ModuleName {
			return e, true, nil
		}
	}
	return catalog.LockEntry{}, false, nil
}

// ciDesired is the controller's view of the converged module.
func ciDesired() cirunner.Desired {
	e, ok, err := ciLockEntry()
	if err != nil {
		return cirunner.Desired{Present: true, Err: fmt.Errorf("read module record: %w", err)}
	}
	if !ok {
		return cirunner.Desired{}
	}
	pol, perr := cirunner.ParsePolicy(e.Config)
	return cirunner.Desired{Present: true, Stopped: ciStopped(), Policy: pol, Err: perr}
}

// ciSessionsDeclared reports whether this node declares agent sessions. CI
// slots run only on dedicated CI nodes (2026-11-16 decision).
func ciSessionsDeclared() (bool, error) {
	// The declared-session store refuses root outright, so a root-run worker
	// cannot host declared sessions at all.
	if os.Geteuid() == 0 {
		return false, nil
	}
	snap, err := declaredsession.LoadConfig(network.GetNodeConfigDir())
	if errors.Is(err, declaredsession.ErrUnavailable) {
		// No node directory: nothing is declared.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return len(snap.Sessions) > 0, nil
}

// ciRoleSupported names the platforms that run Linux container slots: Linux
// natively, and Windows inside the dedicated WSL2 distro.
func ciRoleSupported(goos string) bool {
	return goos == "linux" || goos == "windows"
}

func (o *liveModuleOps) ciInstall(ctx context.Context, m reconcile.ModuleAssignment) error {
	if !isCIRunnerModule(m.Source) {
		// A catalog or git module whose name resolves to the reserved native
		// name would collide with the native record.
		return fmt.Errorf("ci-runner: the module name %q is reserved for the native CI runner module", cirunner.ModuleName)
	}
	if !ciRoleSupported(runtime.GOOS) {
		return errors.New("ci-runner: the CI runner role is only supported on Linux and on Windows through WSL2")
	}
	if _, err := cirunner.ParsePolicy(m.Config); err != nil {
		return err
	}
	if declared, err := ciSessionsDeclared(); err != nil {
		return fmt.Errorf("ci-runner: cannot read declared sessions: %w", err)
	} else if declared {
		return errors.New("ci-runner: this node declares agent sessions; the CI runner role runs only on dedicated CI nodes")
	}
	source := m.Source
	if source == "" {
		source = cirunner.ModuleName
	}
	entry := catalog.LockEntry{
		Name:      cirunner.ModuleName,
		Source:    source,
		Config:    m.Config,
		ManagedBy: reconcile.ManagedByDesiredState,
	}
	if err := catalog.UpsertLockEntry(entry); err != nil {
		// Unlike catalog modules there is nothing else to show for the
		// install, so a failed record is a failed install.
		return fmt.Errorf("ci-runner: record module: %w", err)
	}
	if err := setCIStopped(false); err != nil {
		o.log("MODULE_SET: could not clear the ci-runner stopped marker: %v", err)
	}
	o.ciNudge()
	return nil
}

func (o *liveModuleOps) ciUninstall(ctx context.Context) error {
	// Remove the record first, so a controller pass running concurrently sees
	// the module gone and cannot arm a fresh slot after the retire below.
	if err := catalog.DeleteLockEntry(cirunner.ModuleName); err != nil {
		return fmt.Errorf("ci-runner: remove module record: %w", err)
	}
	if c := ciController(); c != nil {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := c.RetireAll(rctx); err != nil {
			o.log("MODULE_SET: ci-runner: retire slots on removal: %v (the controller retries)", err)
		}
		cancel()
	}
	_ = setCIStopped(false)
	o.ciNudge()
	return nil
}

func (o *liveModuleOps) ciStart(ctx context.Context) error {
	if err := setCIStopped(false); err != nil {
		return err
	}
	// No error when the node is not provisioned yet: that is the normal first
	// state (the row arrives before the root step) and it is already reported
	// as the module's health and on the heartbeat, with the command. Failing
	// here would only repeat it as a reconcile pass error every pass.
	o.ciNudge()
	return nil
}

func (o *liveModuleOps) ciStop(ctx context.Context) error {
	if err := setCIStopped(true); err != nil {
		return err
	}
	if c := ciController(); c != nil {
		rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		if err := c.RetireAll(rctx); err != nil {
			o.log("MODULE_SET: ci-runner: retire slots on stop: %v (the controller retries)", err)
		}
		cancel()
	}
	o.ciNudge()
	return nil
}

func (o *liveModuleOps) ciNudge() {
	if c := ciController(); c != nil {
		c.Nudge()
	}
}

func ciProvisionMessage(st cirunner.ProvisionState) string {
	msg := st.Status
	if st.Detail != "" {
		msg += ": " + st.Detail
	}
	if st.Command != "" {
		msg += " (run: " + st.Command + ")"
	}
	return msg
}

// ciModuleHealth is the module's health for both ActualState reporters. The
// operational detail (slots, jobs) is on the heartbeat ci block; here the
// module is running when the role is converged and able to run, and an error
// when the node cannot (not provisioned, refused, supervisor down).
func ciModuleHealth() (reconcile.ModuleHealth, string) {
	if ciStopped() {
		return reconcile.HealthStopped, ""
	}
	if c := ciController(); c != nil {
		if s := c.Snapshot(); s != nil {
			switch s.State {
			case cirunner.StateActive, cirunner.StateDisabled, cirunner.StateDraining:
				return reconcile.HealthRunning, ""
			case "":
			default:
				if s.LastError != "" {
					return reconcile.HealthError, s.LastError
				}
				return reconcile.HealthError, ciProvisionMessage(cirunner.ProvisionState{
					Status: s.Provisioning.Status, Detail: s.Provisioning.Detail, Command: s.Provisioning.Command,
				})
			}
		}
	}
	if st := ciProvisionStateFn(); st.Status != cirunner.ProvisionReady {
		return reconcile.HealthError, ciProvisionMessage(st)
	}
	return reconcile.HealthRunning, ""
}

// ciInstalledModules reports the native module row, if recorded.
func ciInstalledModules() []reconcile.InstalledModule {
	e, ok, err := ciLockEntry()
	if err != nil || !ok {
		return nil
	}
	health, msg := ciModuleHealth()
	source := e.Source
	if source == "" {
		source = cirunner.ModuleName
	}
	return []reconcile.InstalledModule{{
		Name: e.Name, Source: source, Config: e.Config, ManagedBy: e.ManagedBy,
		Health: health, Error: msg,
	}}
}

// ciAwareInspector answers the 60s node-state reporter for the native module
// and defers every other module to the container inspector. The generic
// inspector would look for a citadel-ci-runner container and report the
// module stopped forever.
type ciAwareInspector struct{ base nodestate.ModuleInspector }

func newCIAwareInspector(base nodestate.ModuleInspector) nodestate.ModuleInspector {
	return ciAwareInspector{base: base}
}

func (i ciAwareInspector) Inspect(ctx context.Context, name string) (nodestate.Observation, error) {
	if name == cirunner.ModuleName {
		health, msg := ciModuleHealth()
		switch health {
		case reconcile.HealthRunning:
			return nodestate.Observation{Status: fabricpb.ModuleStatus_MODULE_STATUS_RUNNING, Health: fabricpb.ModuleHealth_MODULE_HEALTH_HEALTHY}, nil
		case reconcile.HealthStopped:
			return nodestate.Observation{Status: fabricpb.ModuleStatus_MODULE_STATUS_STOPPED, Health: fabricpb.ModuleHealth_MODULE_HEALTH_UNSPECIFIED}, nil
		default:
			return nodestate.Observation{}, errors.New(msg)
		}
	}
	if i.base == nil {
		return nodestate.Observation{
			Status: fabricpb.ModuleStatus_MODULE_STATUS_UNSPECIFIED,
			Health: fabricpb.ModuleHealth_MODULE_HEALTH_UNSPECIFIED,
		}, nil
	}
	return i.base.Inspect(ctx, name)
}

// ciBroker adapts the device-authed client to cirunner.Broker.
type ciBroker struct {
	client *redisapi.Client
}

func (b ciBroker) Mint(ctx context.Context, req cirunner.MintRequest) (cirunner.MintResult, error) {
	resp, err := b.client.MintCIRunnerJIT(ctx, redisapi.CIRunnerMintRequest{
		Repo: req.Repo, Slot: req.SlotID, WorkFolder: req.WorkFolder, OS: req.OS, Arch: req.Arch,
	})
	if err != nil {
		return cirunner.MintResult{}, err
	}
	return cirunner.MintResult{
		RunnerID: resp.RunnerID, RunnerName: resp.RunnerName, Labels: resp.Labels,
		JITConfig: cirunner.NewSecret(resp.EncodedJITConfig),
	}, nil
}

func (b ciBroker) Release(ctx context.Context, runnerID int64, reason string) error {
	return b.client.ReleaseCIRunner(ctx, redisapi.CIRunnerReleaseRequest{RunnerID: runnerID, Reason: reason})
}

// runnerPlatform maps this node onto the runner's OS and arch vocabulary.
func runnerPlatform() (string, string) {
	arch := runtime.GOARCH
	switch arch {
	case "amd64":
		arch = "X64"
	case "arm64":
		arch = "ARM64"
	}
	return "Linux", arch
}

// ciTemperatures samples the thermal guard's sensors: the CPU package from
// sysfs and, only when the guard watches it, the hottest NVIDIA GPU.
func ciTemperatures(g cirunner.ThermalGuard) cirunner.ThermalReading {
	var r cirunner.ThermalReading
	if g.CPUMax > 0 {
		if v, ok := cirunner.ReadCPUPackageTemp("/sys"); ok {
			r.CPUCelsius = &v
		}
	}
	if g.GPUMax > 0 {
		if det, err := platform.GetGPUDetector(); err == nil {
			if gpus, err := det.GetGPUInfo(); err == nil {
				r.GPUCelsius = hottestGPUCelsius(gpus)
			}
		}
	}
	return r
}

func hottestGPUCelsius(gpus []platform.GPUInfo) *float64 {
	var out *float64
	for _, g := range gpus {
		s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(g.Temperature), "°C"))
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 || n > 150 {
			continue
		}
		v := float64(n)
		if out == nil || v > *out {
			out = &v
		}
	}
	return out
}

// startCIRunnerController builds and starts the worker's controller. It is
// cheap on a node without the module: one lockfile read per pass and no
// heartbeat block.
func startCIRunnerController(ctx context.Context, client *redisapi.Client, nodeID string, log func(string, ...any)) *cirunner.Controller {
	if !ciRoleSupported(runtime.GOOS) || client == nil || nodeID == "" {
		return nil
	}
	osName, arch := runnerPlatform()
	reimage, remove := ciRuntimeHooks()
	c, err := cirunner.NewController(cirunner.ControllerConfig{
		Desired:          ciDesired,
		Broker:           ciBroker{client: client},
		Supervisor:       cirunner.SocketClient{Path: ciHandoffSocket},
		Provisioning:     ciProvisionStateFn,
		SessionsDeclared: ciSessionsDeclared,
		Temperatures:     ciTemperatures,
		// A Windows node is a person's desktop: slots run only while they
		// are away (guards.owner_active.idle_minutes).
		SharedDesktop: runtime.GOOS == "windows",
		UserIdle:      cirunner.UserIdle,
		Reimage:       reimage,
		Remove:        remove,
		OS:            osName,
		Arch:          arch,
		Log:           log,
	})
	if err != nil {
		log("ci-runner: controller not started: %v", err)
		return nil
	}
	ciControllerPtr.Store(c)
	go c.Run(ctx)
	return c
}
