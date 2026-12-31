package status

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/apps"
	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/clockstate"
	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/desktop"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	nativesvc "github.com/aceteam-ai/citadel-cli/internal/services"
	"github.com/aceteam-ai/citadel-cli/services"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/host"
	"github.com/shirou/gopsutil/v3/mem"
)

// Collector gathers status metrics from the system, GPU, and services.
type Collector struct {
	role             string
	clockState       clockstate.Provider
	nodeName         string
	configDir        string
	services         []ServiceConfig
	startTime        time.Time
	modelDiscovery   *ModelDiscovery
	capsMu           sync.RWMutex                      // guards capabilities (replaced when meeting turns healthy, citadel-cli#1758)
	capabilities     *NodeCapabilities                 // cached capabilities (set at startup; may be replaced by SetCapabilities)
	workerLiveness   func() *WorkerLiveness            // live worker consume-loop liveness (issue #548), optional
	swapStats        func() *SwapActivity              // live model-hotswap activity (citadel #717), optional
	reconcileHealth  func() *ReconcileHealth           // live full-wipe-guard refusal state (citadel #742), optional
	idleTracker      *IdleTracker                      // metrics-based per-service idle detection (aceteam#4472 / citadel #416)
	fpIdleTracker    *FootprintIdleTracker             // footprint-derived idle for engines #416 can't scrape (citadel #421)
	netIdleTracker   *IdleTracker                      // network-activity idle for non-vLLM services (citadel #433)
	reqLog           *requestLog                       // node-routed request log, every engine (citadel #691)
	pinnedServices   map[string]bool                   // node pinned_services allowlist -> ServiceInfo.Pinned (citadel #577)
	modelHotswap     bool                              // advertise installed-vs-resident models (citadel #632)
	reservations     func() []GPUReservation           // live job-scoped GPU reservations (citadel #832), optional
	gpuArbitration   func() []GPUServiceState          // per-service GPU priority/reservation/preemption state, optional
	laneActivity     func() []LaneActivity             // live bounded-execution-lane activity (citadel #908), optional
	heavyRuns        func() *HeavyRunActivity          // heavy slot and recent heavy runs (citadel-cli#2181), optional
	pairingDisplay   func() *PairingDisplayCapability  // live pairing-display capability probe (citadel #659), optional
	cacheReport      func() *CacheReport               // live cache-index attribution (citadel #682 P3), optional
	browseRecovery   func() bool                       // live scoped co-browse job-recovery support, optional
	jobTypes         func() []string                   // live registered worker job types (aceteam #9962), optional
	permissions      func() *config.Permissions        // authoritative node permission policy, optional
	visibleGPUs      []string                          // nil = all devices
	appPods          func() []AppInfo                  // live hosted-app pod entries (CRAM A1, aceteam#9672), optional
	sandboxedModules func() *SandboxedModuleCapability // generic sandboxed-module runtime availability (citadel-cli#1288), optional
	nvrHealth        func() *NVRHealth                 // nvr module per-camera self-heal state (citadel-cli#1295), optional
	radiologyHealth  func() *RadiologyHealth           // radiology module Orthanc health (citadel-cli#1304), optional
	integrations     func() []IntegrationHealth        // declared integration health (citadel-cli#1598), optional
	ciStatus         func() *CIStatus                  // CI runner role (citadel-cli#1536), optional
	storageWorkspace string                            // storage profile: only workspace disk and file jobs
	hostMemory       hostMemorySampler
	memoryCgroups    *memoryCgroupSampler

	documentParseDefault func() (engine, model string) // node default document-parse engine (citadel-cli#2298), optional

	// browserRuntime feeds the browser_runtime block and the `browser` tag
	// (citadel-cli#1766), optional.
	browserRuntime func() platform.BrowserRuntimeStatus
}

// ServiceConfig holds the configuration for a service from the manifest.
type ServiceConfig struct {
	Name        string
	Type        string // "llm", "database", "other"
	ComposeFile string
	Port        int
}

// CollectorConfig holds configuration for the status collector.
type CollectorConfig struct {
	Role string
	// StorageWorkspace selects a minimal storage heartbeat with no GPU,
	// container, desktop, or mesh probes. Empty keeps the ordinary collector.
	StorageWorkspace string
	// Cheap cached provider shared with this process's runner. No inline probe.
	ClockState   clockstate.Provider
	NodeName     string
	ConfigDir    string
	Services     []ServiceConfig
	Capabilities *NodeCapabilities // pre-detected capabilities (optional)
	// WorkerLiveness, when set, returns the live consume-loop liveness attached
	// to each heartbeat so the platform can flag "green but wedged" nodes
	// (issue #548). Optional: nil on nodes with no worker loop.
	WorkerLiveness func() *WorkerLiveness
	// SwapStats, when set, returns live model-hotswap activity attached to each
	// heartbeat so "is this node thrashing?" is answerable without shell access
	// (citadel #717). Optional: nil when no swap manager is wired (hotswap off,
	// no config dir, or a legacy build).
	SwapStats func() *SwapActivity
	// ReconcileHealth, when set, returns the live full-wipe-guard refusal
	// state (citadel #742) so a node whose reconcile pass is stuck refused
	// shows up on the heartbeat instead of only in a log line. Optional: nil
	// when no reconcile loop is wired (pull reconcile disabled, or a legacy
	// build). The provider itself decides presence -- returning nil when not
	// currently refused is what keeps NodeStatus.Reconcile omitted for the
	// healthy/common case; Collect() attaches whatever it returns unconditionally.
	ReconcileHealth func() *ReconcileHealth
	// DocumentParseDefault, when set, returns the node's default document-parse
	// engine and the model it was configured to start with (citadel-cli#2298),
	// read per collection so a changed default shows on the next heartbeat. It
	// is a provider, not a path, so this package reads no node config itself.
	// Return "" when there is no default or the config cannot be read.
	DocumentParseDefault func() (engine, model string)
	// PinnedServices is the node's pinned_services allowlist (citadel #577). Each
	// running service whose name is listed is marked ServiceInfo.Pinned=true so
	// the heartbeat and `citadel services` show pinned vs preemptible. Optional.
	PinnedServices []string
	// ModelHotswap enables installed-vs-resident model advertising in the
	// heartbeat (citadel #632): running engines are marked resident and installed-
	// but-stopped engines are additively advertised as swap-in candidates. Off by
	// default; wired from CITADEL_MODEL_HOTSWAP. Requires ConfigDir to enumerate
	// installed engines. When false the heartbeat output is unchanged.
	ModelHotswap bool
	// Reservations, when set, returns the node's currently-active job-scoped GPU
	// reservations attached to each heartbeat as NodeStatus.GPUReservations
	// (citadel #832). Optional: nil when no reservation provider is wired
	// (legacy build, or a heartbeat path that predates #832).
	Reservations func() []GPUReservation
	// GPUArbitration, when set, returns the manifest's GPU arbitration state
	// (gpu blocks and preemption markers). Collect fills each entry's live
	// VRAM use from the service footprints and attaches the result as
	// NodeStatus.GPUArbitration. Optional.
	GPUArbitration func() []GPUServiceState
	// LaneActivity, when set, returns the node's live bounded-execution-lane
	// activity attached to each heartbeat as NodeStatus.Lanes (citadel #908) so a
	// dispatcher can see a saturated-but-healthy node. Optional: nil when no
	// worker runner is wired (pure status node) or a legacy build.
	LaneActivity func() []LaneActivity
	// HeavyRuns, when set, returns the host's heavy slot count and recent
	// heavy runs (citadel-cli#2181), attached as NodeStatus.HeavyRuns.
	// Optional: nil leaves the field omitted.
	HeavyRuns func() *HeavyRunActivity
	// PairingDisplay, when set, returns the node's live pairing-display
	// capability (citadel #659 P0), attached to each heartbeat as
	// NodeStatus.PairingDisplay. The provider itself decides presence --
	// returning nil when this node cannot currently render is what keeps
	// NodeStatus.PairingDisplay omitted for the common (headless) case.
	// Optional: nil on a legacy build.
	PairingDisplay func() *PairingDisplayCapability
	// CacheReport, when set, returns the node's live cache-index attribution
	// attached to each heartbeat as NodeStatus.Cache (citadel #682 P3). See
	// cacheReportFrom (cmd/work.go) for the projection. Optional: nil when no
	// cache index store is wired (any process other than `citadel work`, or
	// a legacy build).
	CacheReport func() *CacheReport
	// JobTypes, when set, returns the exact registered worker handler set for
	// capability-aware dispatch. nil or an empty result leaves job_types omitted
	// until the live runner is fully registered.
	JobTypes func() []string
	// CobrowseJobRecovery reads the live configured recovery adapter.
	CobrowseJobRecovery func() bool
	// BrowserRuntime, when set, reads the node's browser runtime for the
	// heartbeat browser_runtime block and the `browser` tag (citadel-cli#1766).
	BrowserRuntime func() platform.BrowserRuntimeStatus
	// VisibleGPUs, when non-nil, limits GPU metrics to these device indexes
	// (CUDA_VISIBLE_DEVICES entries). A batch allocation reports only the GPUs
	// its scheduler gave it; an empty non-nil slice reports none. nil (every
	// ordinary node) reports all devices.
	VisibleGPUs []string
	// PermissionsProvider returns the authoritative node permission policy for
	// capability advertisement. It is deliberately a provider, rather than a
	// ConfigDir resolved inside status: a worker may run as root while a status
	// caller has a different HOME. Nil preserves the secure default-deny posture.
	PermissionsProvider func() *config.Permissions
	// AppPods, when set, returns the node's hosted-app pod entries (CRAM slice
	// A1, aceteam#9672) appended to NodeStatus.Apps. Injected from cmd (built off
	// jobs.AppPodRunner.List) so internal/status stays free of the container
	// runtime / catalog import, mirroring Reservations/PinnedServices. Optional:
	// nil on a pure status node or a legacy build leaves Apps unchanged.
	AppPods func() []AppInfo
	// SandboxedModules, when set, returns the node's generic sandboxed-module
	// runtime availability (citadel-cli#1288), attached to
	// NodeStatus.Capabilities.SandboxedModules. Injected from cmd (projected from
	// jobs.ProbeSandboxedRuntime) so internal/status stays free of the container
	// runtime / catalog import, mirroring AppPods. Optional: nil on a legacy build
	// or a node with no provider wired leaves the capability omitted.
	SandboxedModules func() *SandboxedModuleCapability
	// NVRHealth, when set, returns the nvr module's per-camera self-heal state
	// (citadel-cli#1295), attached to NodeStatus.NVR. Injected from cmd
	// (projected from nvr.Monitor.Snapshot) so internal/status stays free of
	// the container runtime / nvr import, mirroring AppPods/Reservations.
	// Optional: nil on any node without the nvr module installed, with
	// self-heal disabled, or a legacy build leaves NodeStatus.NVR omitted.
	NVRHealth func() *NVRHealth
	// RadiologyHealth, when set, returns the cached authenticated Orthanc probe
	// (citadel-cli#1304), attached to NodeStatus.Radiology. It must not probe:
	// RadiologyMonitor.Snapshot is a memory read. Nil leaves the field omitted.
	RadiologyHealth func() *RadiologyHealth
	// Integrations, when set, returns the declared integration health block
	// (citadel-cli#1598), attached to NodeStatus.Integrations. Injected from cmd
	// (projected from status.IntegrationMonitor.Snapshot) so internal/status stays
	// free of the provisioned-service registry / bridge packages. Optional: nil
	// on a node that declares no integration or a legacy build leaves the field
	// omitted.
	Integrations func() []IntegrationHealth
	// CIStatus, when set, returns the CI runner role block (citadel-cli#1536),
	// attached to NodeStatus.CI. Injected from cmd (projected from the
	// worker's cirunner.Controller). Optional: nil, or a provider returning
	// nil, leaves NodeStatus.CI omitted.
	CIStatus func() *CIStatus
	// MemoryCgroupSamples is a fixture seam. Production reads only the local
	// cgroup v2 tree and systemd-oomd journal; nil uses that bounded reader.
	MemoryCgroupSamples func() (*memoryCgroupObservation, error)
	// EnableMemoryCgroups limits the local cgroup probe to the worker heartbeat.
	EnableMemoryCgroups bool
	// MemoryCgroupsStateDir stores event watermarks across worker restarts.
	// If the directory was created by another user (e.g. a root-run worker) a
	// later unprivileged worker cannot write it; telemetry then reports a
	// reason until the directory is re-owned to the worker user.
	MemoryCgroupsStateDir string
}

// NewCollector creates a new status collector.
func NewCollector(cfg CollectorConfig) *Collector {
	probe := cfg.MemoryCgroupSamples
	if probe == nil && cfg.EnableMemoryCgroups {
		probe = nativeMemoryCgroupObservation
	}
	memoryCgroups := newMemoryCgroupSampler(probe)
	memoryCgroups.setStateDir(cfg.MemoryCgroupsStateDir)
	return &Collector{
		role:             cfg.Role,
		clockState:       cfg.ClockState,
		nodeName:         cfg.NodeName,
		configDir:        cfg.ConfigDir,
		services:         cfg.Services,
		startTime:        time.Now(),
		modelDiscovery:   NewModelDiscovery(),
		capabilities:     cfg.Capabilities,
		workerLiveness:   cfg.WorkerLiveness,
		swapStats:        cfg.SwapStats,
		reconcileHealth:  cfg.ReconcileHealth,
		idleTracker:      NewIdleTracker(IdleThresholdSeconds()),
		fpIdleTracker:    NewFootprintIdleTracker(),
		netIdleTracker:   NewIdleTracker(IdleThresholdSeconds()),
		reqLog:           nodeRequestLog,
		pinnedServices:   toStringSet(cfg.PinnedServices),
		modelHotswap:     cfg.ModelHotswap,
		reservations:     cfg.Reservations,
		gpuArbitration:   cfg.GPUArbitration,
		laneActivity:     cfg.LaneActivity,
		heavyRuns:        cfg.HeavyRuns,
		pairingDisplay:   cfg.PairingDisplay,
		cacheReport:      cfg.CacheReport,
		jobTypes:         cfg.JobTypes,
		browseRecovery:   cfg.CobrowseJobRecovery,
		browserRuntime:   cfg.BrowserRuntime,
		storageWorkspace: cfg.StorageWorkspace,
		permissions:      cfg.PermissionsProvider,
		visibleGPUs:      cfg.VisibleGPUs,
		appPods:          cfg.AppPods,
		sandboxedModules: cfg.SandboxedModules,
		nvrHealth:        cfg.NVRHealth,
		radiologyHealth:  cfg.RadiologyHealth,
		integrations:     cfg.Integrations,
		ciStatus:         cfg.CIStatus,
		memoryCgroups:    memoryCgroups,

		documentParseDefault: cfg.DocumentParseDefault,
	}
}

// capabilityPermissions gets the node policy at collection time so a persisted
// policy change is reflected by the next heartbeat without consulting the
// invoker-scoped platform config directory. A missing or nil provider fails
// closed for Console/Desktop/Files via DefaultPermissions.
func (c *Collector) capabilityPermissions() *config.Permissions {
	if c.permissions == nil {
		return config.DefaultPermissions()
	}
	if perms := c.permissions(); perms != nil {
		return perms
	}
	return config.DefaultPermissions()
}

// nodeRoutedIdle returns the IdleState derived from locally-recorded
// node-routed requests for the named engine (citadel #691), or nil when no
// such request has ever been recorded for it.
func (c *Collector) nodeRoutedIdle(engine string) *IdleState {
	if c.reqLog == nil {
		return nil
	}
	threshold := time.Duration(IdleThresholdSeconds()) * time.Second
	st, ok := c.reqLog.idleState(engine, threshold)
	if !ok {
		return nil
	}
	return &st
}

// applyNodeRoutedRequestSignal folds the node-routed request log (citadel
// #691) into every running service/app's IdleState, in ONE central pass run
// LAST -- after collectServiceStatus, collectManagedEngineStatus,
// collectEmbeddingServiceStatus, the collectRunningEmbeddedServices backstop,
// and attachFootprints have all already produced whatever scrape/network/
// footprint-derived signal they could (Collect() ordering). Centralizing here
// (rather than a fallback wired into each producer) is what makes the
// backstop-reported engines (diffusers, sglang, kokoro, transcribe,
// extraction -- see collectRunningEmbeddedServices) get the same
// last_request_at coverage as the explicitly-probed ones: iterating
// status.Services once, after assembly, does not care which producer emitted
// a given entry.
//
// A "starting" service is skipped entirely: an engine that has not answered
// any probe this cycle must not surface a stale local timestamp as if it were
// live right now, matching the existing !responded contract in
// collectManagedEngineStatus (TestCollectManagedEngineStatus_
// UnresponsiveEngineIsStarting).
func (c *Collector) applyNodeRoutedRequestSignal(status *NodeStatus) {
	if c.reqLog == nil {
		return
	}
	for i := range status.Services {
		svc := &status.Services[i]
		if svc.Status != ServiceStatusRunning || svc.Health == HealthStatusStarting {
			continue
		}
		c.mergeNodeRoutedSignal(svc.Name, &svc.IdleState)
	}
	for i := range status.Apps {
		app := &status.Apps[i]
		if app.Status != "running" {
			continue
		}
		c.mergeNodeRoutedSignal(app.Name, &app.IdleState)
	}
}

// applyModelLicenseSignal additively attaches a recorded model_license
// (ModelLicenseFor, model_license.go) to any running service that has one.
// Never overwrites an already-set value (defensive; nothing sets one before
// this runs today) and never touches Status/Health/anything else -- a plain
// fill-if-empty over the fully-assembled status.Services, run in the same
// central-pass style as applyNodeRoutedRequestSignal so it covers every
// producer (the managed-engine probe, the embedding probe, and the
// collectRunningEmbeddedServices backstop kokoro/omnivoice ride) without a
// per-producer wiring checklist.
func (c *Collector) applyModelLicenseSignal(status *NodeStatus) {
	for i := range status.Services {
		svc := &status.Services[i]
		if svc.ModelLicense != "" {
			continue
		}
		if license, ok := ModelLicenseFor(svc.Name); ok && license != "" {
			svc.ModelLicense = license
		}
	}
}

// mergeNodeRoutedSignal folds the node-routed request log into an
// already-derived IdleState, following one rule: it may only ADD information
// (a last_request_at where none existed) or REDUCE apparent idleness, never
// manufacture idleness a more precise/more authoritative signal already ruled
// out.
//
// Why that direction only: a coarse local record can be stale relative to a
// live, more precise signal -- e.g. one long-running dispatch stamped once at
// request start, still in flight past the idle threshold with the engine
// visibly busy on GPU. Letting a stale local timestamp flip an existing
// Idle=false to Idle=true would hand autostop.go (idle && idle_seconds >=
// threshold, default OFF but real once enabled) grounds to evict a genuinely
// working engine -- worse than the "never" this issue is fixing. A false
// "still looks busy" costs nothing (idle_seconds is a hair stale); a false
// "idle" can evict.
//
// dst is the *IdleState the existing scrape/network/footprint cascade already
// produced for this service (nil if none did).
func (c *Collector) mergeNodeRoutedSignal(engine string, dst **IdleState) {
	local := c.nodeRoutedIdle(engine)
	if local == nil {
		return // no node-routed request ever recorded; nothing to add
	}
	if *dst == nil {
		// No other signal exists at all. A LastRequestAt is always safe to adopt
		// -- it is purely informational and "unknown" was already being reported
		// as "never". Idle/IdleSeconds are NOT: this is a single, uncorroborated
		// local stamp with no other signal to check it against, so adopting
		// local.Idle=true here would let one stale dispatch (recorded once, e.g.
		// at the start of a still-in-flight request, or the engine's only
		// visible traffic being direct-to-port and therefore invisible to this
		// recorder) manufacture Idle=true out of thin air -- exactly what
		// autostop.go's "an absent/unknown signal is never treated as idle"
		// guard (#416) exists to prevent. So: adopt the timestamp unconditionally,
		// but only adopt Idle/IdleSeconds when the local record itself says NOT
		// idle. When local.Idle is true, the zero-value IdleState{Idle: false,
		// IdleSeconds: 0} is used instead -- "not (yet) proven idle", matching the
		// pre-#691 behavior of reporting no idle signal, but now with the
		// timestamp this issue exists to add.
		fresh := &IdleState{LastRequestAt: local.LastRequestAt}
		if !local.Idle {
			fresh.Idle = local.Idle
			fresh.IdleSeconds = local.IdleSeconds
		}
		*dst = fresh
		return
	}
	existing := *dst
	// A proven request is always safe to record, and taking the MORE RECENT of
	// the two timestamps can only ever agree with or reduce apparent idleness.
	if existing.LastRequestAt == nil || (local.LastRequestAt != nil && local.LastRequestAt.After(*existing.LastRequestAt)) {
		existing.LastRequestAt = local.LastRequestAt
	}
	// Only ever downgrade Idle=true -> false, and only ever shrink IdleSeconds.
	// Never the reverse.
	if !local.Idle && existing.Idle {
		existing.Idle = false
	}
	if local.IdleSeconds < existing.IdleSeconds {
		existing.IdleSeconds = local.IdleSeconds
	}
}

// toStringSet builds a lookup set from a slice, trimming blanks. Returns nil for
// an empty input so a caller can cheaply test len()==0.
func toStringSet(items []string) map[string]bool {
	if len(items) == 0 {
		return nil
	}
	set := make(map[string]bool, len(items))
	for _, it := range items {
		if it = strings.TrimSpace(it); it != "" {
			set[it] = true
		}
	}
	return set
}

// SetCapabilities sets the cached capabilities for heartbeat publishing.
// It is safe to call while Collect runs; callers must pass a fresh value rather
// than mutating one already set.
func (c *Collector) SetCapabilities(caps *NodeCapabilities) {
	c.capsMu.Lock()
	c.capabilities = caps
	c.capsMu.Unlock()
}

func (c *Collector) clockSynchronization() *bool {
	if c.clockState == nil {
		return nil
	}
	return clockstate.Boolean(c.clockState.Snapshot())
}

// statusHeader projects only cached startup policy and clock observations.
func (c *Collector) statusHeader() *NodeStatus {
	return &NodeStatus{
		Role:      c.role,
		NTPSynced: c.clockSynchronization(),
		Version:   StatusVersion,
		Timestamp: time.Now().UTC(),
	}
}

// Collect gathers all status metrics and returns a NodeStatus.
func (c *Collector) Collect() (*NodeStatus, error) {
	status := c.statusHeader()
	if c.storageWorkspace != "" {
		// The storage worker has no local services or interactive surfaces.
		// Keep this path separate so a heartbeat cannot start a GPU, desktop,
		// container, or mesh probe on a small storage appliance.
		status.Node = NodeInfo{Name: c.nodeName, UptimeSeconds: int64(time.Since(c.startTime).Seconds())}
		if v, err := mem.VirtualMemory(); err == nil {
			status.System.MemoryTotalGB = float64(v.Total) / (1 << 30)
			status.System.MemoryAvailableGB = float64(v.Available) / (1 << 30)
		}
		if d, err := disk.Usage(c.storageWorkspace); err == nil {
			status.System.DiskTotalGB = float64(d.Total) / (1 << 30)
			status.System.DiskAvailableGB = float64(d.Free) / (1 << 30)
		}
		files := c.capabilityPermissions().Files
		no := false
		status.Capabilities = &NodeCapabilities{Console: &no, Desktop: &no, Files: &files, GPU: &no, H264: &no}
		if c.jobTypes != nil {
			status.Capabilities.JobTypes = c.jobTypes()
		}
		return status, nil
	}

	// Collect node info
	status.Node = c.collectNodeInfo()

	// Collect system metrics
	status.System = c.collectSystemMetrics()
	status.MemoryCgroups = c.memoryCgroups.collect(status.System.MemoryAvailableGB)

	// Collect GPU metrics
	status.GPU = c.collectGPUMetrics()

	// Collect service status
	status.Services = c.collectServiceStatus()

	// Collect status for managed serving engines that are running but not
	// present in the manifest-driven services list (the common case: c.services
	// is nil in the heartbeat path). This is what surfaces the per-service idle
	// signal for a running vLLM in the heartbeat (citadel #416). Skip any engine
	// already reported by the manifest-driven path above to avoid a duplicate
	// entry when both paths are active.
	reported := make(map[string]struct{}, len(status.Services))
	for _, svc := range status.Services {
		reported[svc.Name] = struct{}{}
	}

	// Enumerate the running "citadel-<name>" containers ONCE and thread the set
	// through every service collector below (aceteam#7148). One container-runtime
	// call per heartbeat instead of one per known engine, and, the reason it
	// exists, a single source of truth for "what is actually up" that no longer
	// depends on a service appearing in a hardcoded probe list.
	runningServices := runningEmbeddedServices(containerRuntimeBin())

	for _, eng := range c.collectManagedEngineStatus(runningServices) {
		if _, dup := reported[eng.Name]; dup {
			continue
		}
		reported[eng.Name] = struct{}{}
		status.Services = append(status.Services, eng)
	}

	// Advertise running embedding services (e.g. TEI) with Type=embedding. This
	// is the discovery signal the sovereign-RAG backend matches on to embed on
	// the org's own node; like the engine probe it runs in the heartbeat path
	// where c.services is nil, so a manifest entry is not required.
	for _, emb := range c.collectEmbeddingServiceStatus(runningServices) {
		if _, dup := reported[emb.Name]; dup {
			continue
		}
		reported[emb.Name] = struct{}{}
		status.Services = append(status.Services, emb)
	}

	// Backstop: every OTHER running embedded-compose service (kokoro, transcribe,
	// diffusers, extraction, sglang). None of these has a probe above,
	// so before #7148 a node running them reported nothing at all: the operator
	// saw an empty node right after a successful deploy, and an unreported
	// service can never be flagged idle or reclaimable either.
	for _, svc := range collectRunningEmbeddedServices(runningServices, reported) {
		reported[svc.Name] = struct{}{}
		status.Services = append(status.Services, svc)
	}

	// Mark pinned services (citadel #577) so the heartbeat and `citadel services`
	// can show pinned vs preemptible. A pinned service is never auto-evicted to
	// make room for another deploy.
	if len(c.pinnedServices) > 0 {
		for i := range status.Services {
			if c.pinnedServices[status.Services[i].Name] {
				status.Services[i].Pinned = true
			}
		}
	}

	// Collect installed app status (catalog apps) plus any hosted-app pods
	// (CRAM slice A1, aceteam#9672). The hosted-app lister is injected from cmd
	// (CollectorConfig.AppPods) so internal/status does not import the container
	// runtime / catalog layer, mirroring PinnedServices/Reservations.
	status.Apps = c.collectAppStatus()
	if c.appPods != nil {
		status.Apps = append(status.Apps, c.appPods()...)
	}

	// Attach live resource footprints (CPU/RAM/VRAM/GPU) to running managed
	// services and apps in one batched pass (citadel #421). This is what makes
	// the heartbeat and TUI resource-aware: a running-but-idle vLLM/diffusers
	// holding GPU/RAM is now visible instead of a bare "running" with no
	// footprint. One stats call + one nvidia-smi pair for the whole set.
	c.attachFootprints(status)

	// Node-routed request fallback (citadel #691): backfills last_request_at
	// (and, safely, idle/idle_seconds) for every running service/app using
	// requests THIS node itself dispatched -- the gateway's chat router and the
	// worker's llm_inference handler -- covering engines the scrape/network/
	// footprint cascade above still leaves without any signal (ollama, bonsai,
	// diffusers, sglang, ...). MUST run after attachFootprints: it only ever
	// adds a timestamp or reduces reported idleness relative to what the
	// cascade already decided, never the reverse. See
	// applyNodeRoutedRequestSignal for why that direction is load-bearing.
	c.applyNodeRoutedRequestSignal(status)

	// Model license signal (citadel-cli#1007): additively attach a recorded
	// model_license (from a backend's own /info, see model_license.go) to any
	// running service that has one. Order relative to the request signal above
	// does not matter -- unlike mergeNodeRoutedSignal there is exactly one
	// producer here, so this is a plain fill-if-empty, never a "more precise
	// signal already ruled this out" decision.
	c.applyModelLicenseSignal(status)

	// Model hotswap (#632, default OFF): mark running engines resident and
	// additively advertise installed-but-stopped engines as swap-in candidates.
	// Runs after footprints so a resident engine's VRAM estimate can use its live
	// footprint. `reported` still holds the names already in status.Services, so a
	// running engine is never duplicated by the installed-engine pass. Flag-off:
	// never called, heartbeat unchanged.
	if c.modelHotswap {
		c.applyModelHotswap(status, reported)
	}

	// Advertise the installed document-parse engines (citadel-cli#2298),
	// derived from the registry role plus what this pass found running or
	// materialized. Runs after hotswap so an installed-but-stopped engine it
	// already listed is classified, not duplicated.
	status.DocumentParse = c.documentParseEngines(status)

	// Include cached capabilities if available. Copy the cached struct rather
	// than aliasing it, so populating the per-heartbeat capability flags below
	// does not mutate the shared cached value (Collect may run concurrently for
	// the status server and the heartbeat publisher).
	c.capsMu.RLock()
	if c.capabilities != nil {
		capsCopy := *c.capabilities
		status.Capabilities = &capsCopy
	}
	c.capsMu.RUnlock()

	// Collect desktop capabilities
	status.Desktop = desktop.DetectCapabilities()

	// Advertise a flat desktop capability map in the handshake so the server can
	// gate desktop affordances per node (headless nodes report desktop=false).
	if status.Desktop != nil && status.Desktop.Session != nil {
		status.DesktopCapabilities = status.Desktop.Session.CapabilityMap()
	}

	// Detect VNC server status for top-level vnc_port field.
	// Check embedded VNC server first (TUI-managed), then external (TightVNC etc).
	if port := platform.EmbeddedVNCPort(); port > 0 {
		status.VNCPort = port
	} else {
		vncMgr := platform.GetVNCManager()
		if vncMgr.IsRunning() {
			status.VNCPort = vncMgr.Port()
		}
	}

	// Report the four real node-capability flags (console/desktop/files/gpu) so
	// the AceTeam Fabric UI shows true availability (citadel-cli#324). Ensure a
	// capabilities block exists even when no pre-detected NodeCapabilities was
	// supplied, then populate the flags. Desktop is derived from the VNCPort
	// already computed above to avoid a redundant probe.
	if status.Capabilities == nil {
		status.Capabilities = &NodeCapabilities{}
	}
	populateCapabilityFlags(status.Capabilities, status.VNCPort, c.capabilityPermissions())

	// Advertise the serving services this build can deploy (embedded ServiceMap
	// keys) so the fabric can schedule engine-specific deploys only to capable
	// nodes (aceteam#4483).
	populateServices(status.Capabilities, runtime.GOOS, platform.NvidiaGPUCountForCompose, status.Services...)

	// Advertise the live registered handler set rather than a static version or
	// platform matrix. The provider is wired only after permission/configuration
	// gates have selected the actual handlers, so disabled or unavailable
	// surfaces never appear dispatchable.
	if c.jobTypes != nil {
		status.Capabilities.JobTypes = c.jobTypes()
	}
	// Clear a cached value too: unsupported/disabled is never a stale true.
	status.Capabilities.CobrowseJobRecovery = nil
	if c.browseRecovery != nil {
		enabled := c.browseRecovery()
		status.Capabilities.CobrowseJobRecovery = &enabled
	}

	// The browser runtime block and the `browser` tag come from one read, so
	// the tag is never advertised without a ready block (citadel-cli#1766).
	if c.browserRuntime != nil {
		status.BrowserRuntime = browserRuntimeFrom(c.browserRuntime())
		status.Capabilities.Tags = withTag(status.Capabilities.Tags, BrowserTag,
			status.BrowserRuntime.State == platform.BrowserRuntimeReady)
	}

	// Advertise the generic sandboxed-module runtime availability (citadel-cli
	// #1288) so a dispatcher routes untrusted-input helper work only to capable
	// nodes. The provider is the single probe shared with the dispatch guard, so
	// the heartbeat and node-side refusal can never disagree. Additive: a nil
	// provider leaves the capability omitted.
	if c.sandboxedModules != nil {
		status.Capabilities.SandboxedModules = c.sandboxedModules()
	}

	// Attach live worker consume-loop liveness so the platform can distinguish a
	// heartbeating-but-wedged node from one actually draining jobs (issue #548).
	if c.workerLiveness != nil {
		status.Worker = c.workerLiveness()
	}

	// Attach live model-hotswap activity so "is this node thrashing?" is
	// answerable from the heartbeat (issue #717). Additive: nil provider (no
	// swap manager wired) leaves the field omitted exactly as before this change.
	if c.swapStats != nil {
		status.Swap = c.swapStats()
	}

	// Attach the full-wipe-guard refusal state, when refused (citadel #742).
	// The provider itself returns nil while healthy/never-refused, so this
	// assignment is a no-op (status.Reconcile stays nil -> omitted) for the
	// common case.
	if c.reconcileHealth != nil {
		status.Reconcile = c.reconcileHealth()
	}

	// Attach active job-scoped GPU reservations so a heartbeat consumer can see
	// which services are durably held down by a reservation, not just a plain
	// #577 preemption (citadel-cli#832). Additive: nil provider leaves the
	// field omitted exactly as before this change.
	if c.gpuArbitration != nil {
		status.GPUArbitration = gpuArbitrationWithUsage(c.gpuArbitration(), status.Services)
	}
	if c.reservations != nil {
		status.GPUReservations = c.reservations()
	}

	// Attach live bounded-execution-lane activity so a dispatcher can see a
	// saturated-but-healthy node (citadel-cli#908). Additive: nil provider
	// leaves the field omitted exactly as before this change.
	if c.laneActivity != nil {
		status.Lanes = c.laneActivity()
	}
	if c.heavyRuns != nil {
		status.HeavyRuns = c.heavyRuns()
	}

	// Attach the pairing-display capability probe (citadel-cli#659 P0): can
	// this node render a platform-pushed node:exec pairing code right now?
	// The provider itself returns nil while not capable, so this is a no-op
	// (status.PairingDisplay stays nil -> omitted) for the common headless
	// case.
	if c.pairingDisplay != nil {
		status.PairingDisplay = c.pairingDisplay()
	}

	// Attach the live cache-index attribution (citadel #682 P3). Additive:
	// nil provider (no cache index store wired) leaves the field omitted.
	if c.cacheReport != nil {
		status.Cache = c.cacheReport()
	}

	// Attach the nvr module's per-camera self-heal state (citadel-cli#1295).
	// Additive: nil provider (no nvr module / self-heal disabled) leaves
	// NodeStatus.NVR omitted exactly as before this change.
	if c.nvrHealth != nil {
		status.NVR = c.nvrHealth()
	}

	// Attach the radiology module's cached Orthanc health (citadel-cli#1304).
	// Additive: a nil provider leaves NodeStatus.Radiology omitted.
	if c.radiologyHealth != nil {
		status.Radiology = c.radiologyHealth()
	}

	// Attach declared integration health (citadel-cli#1598). Additive: a nil
	// provider (no integration declared) leaves NodeStatus.Integrations omitted
	// exactly as before this change.
	if c.integrations != nil {
		status.Integrations = c.integrations()
	}

	// Attach the CI runner role block (citadel-cli#1536). Additive: a nil
	// provider or a nil block leaves NodeStatus.CI omitted.
	if c.ciStatus != nil {
		status.CI = c.ciStatus()
	}

	return status, nil
}

// WorkerLivenessSnapshot returns the live worker consume-loop liveness WITHOUT
// running a collection. Collect() gathers docker stats and nvidia-smi output;
// this block needs neither (it is an in-memory snapshot plus a live read off the
// API client), so a caller that only wants liveness must not pay for the sweep
// (citadel-cli#735). Returns nil when no provider was wired: a status server
// with no consume loop behind it, not an error.
func (c *Collector) WorkerLivenessSnapshot() *WorkerLiveness {
	if c.workerLiveness == nil {
		return nil
	}
	return c.workerLiveness()
}

// populateServices advertises the runnable host set without confusing unknown
// GPU evidence with absence. It does not limit the set to configured services.
func populateServices(caps *NodeCapabilities, goos string, gpuCount func() int, observed ...ServiceInfo) {
	var serving []string
	for _, svc := range observed {
		// Reuse this heartbeat's successful readiness observation. Cached
		// Engines/configuration and an unready container are not adoption proof.
		if svc.Name == "vllm" && svc.Status == ServiceStatusRunning && svc.Health == HealthStatusOK && svc.Port > 0 {
			serving = append(serving, svc.Name)
		}
	}
	caps.AvailableServices = services.FilterByComputeCap(
		services.AvailableServicesForHost(goos, gpuCount, serving...), engineGPUComputeCapsFn)
}

// CollectCompact returns a minimal status suitable for heartbeats.
func (c *Collector) CollectCompact() (*NodeStatus, error) {
	return c.Collect() // For now, same as full collection
}

// collectNodeInfo gathers basic node identification.
func (c *Collector) collectNodeInfo() NodeInfo {
	info := NodeInfo{
		Name:          c.nodeName,
		UptimeSeconds: int64(time.Since(c.startTime).Seconds()),
	}

	// Get Network IP - populate both fields for backwards compatibility
	networkIP := c.getNetworkIP()
	info.NetworkIP = networkIP
	info.TailscaleIP = networkIP // Kept for backwards compatibility

	return info
}

// getNetworkIP retrieves the node's AceTeam Network IP address.
func (c *Collector) getNetworkIP() string {
	ip, err := network.GetGlobalIPv4()
	if err != nil {
		return ""
	}
	return ip
}

// collectSystemMetrics gathers CPU, memory, and disk utilization.
func (c *Collector) collectSystemMetrics() SystemMetrics {
	metrics := collectCapacityMetrics(nativeCapacityProbes())
	collectHostMemoryMetrics(&metrics, &c.hostMemory, nativeHostMemoryProbes())

	// Memory
	if v, err := mem.VirtualMemory(); err == nil {
		metrics.MemoryUsedGB = float64(v.Used) / (1024 * 1024 * 1024)
		metrics.MemoryTotalGB = float64(v.Total) / (1024 * 1024 * 1024)
		metrics.MemoryPercent = v.UsedPercent
		// Available (not Free) is what scheduling should gate on: it already
		// accounts for reclaimable page cache. See SystemMetrics.MemoryAvailableGB.
		metrics.MemoryAvailableGB = float64(v.Available) / (1024 * 1024 * 1024)
	}

	// CPU
	if percentages, err := CPUPercent(100*time.Millisecond, false); err == nil && len(percentages) > 0 {
		metrics.CPUPercent = percentages[0]
	}

	// Disk
	if d, err := disk.Usage("/"); err == nil {
		metrics.DiskUsedGB = float64(d.Used) / (1024 * 1024 * 1024)
		metrics.DiskTotalGB = float64(d.Total) / (1024 * 1024 * 1024)
		metrics.DiskPercent = d.UsedPercent
		metrics.DiskAvailableGB = float64(d.Free) / (1024 * 1024 * 1024)
	}

	return metrics
}

// collectGPUMetrics gathers GPU utilization from NVIDIA or Metal.
func (c *Collector) collectGPUMetrics() []GPUMetrics {
	detector, err := platform.GetGPUDetector()
	if err != nil || !detector.HasGPU() {
		return nil
	}

	gpuInfos, err := detector.GetGPUInfo()
	if err != nil {
		return nil
	}

	gpuMetrics := make([]GPUMetrics, 0, len(gpuInfos))
	for i, gpu := range gpuInfos {
		metrics := GPUMetrics{
			Index:  i,
			Name:   gpu.Name,
			Driver: gpu.Driver,
		}

		// Apple Silicon: the GPU shares the system's unified memory pool, which
		// system_profiler does not report as VRAM (citadel-cli#1042). Report the
		// real total/used/available system RAM as the GPU memory figures, flagged
		// unified:true. Available (not total-minus-used) is the honest free
		// signal — the same argument MemoryFreeMB makes for nvidia-smi (#833) —
		// so freeVRAMBytes reads a truthful free number for a Mac.
		if gpu.Unified {
			metrics.Unified = true
			metrics.Cores = gpu.Cores
			if v, err := mem.VirtualMemory(); err == nil {
				metrics.MemoryTotalMB = int(v.Total / (1024 * 1024))
				metrics.MemoryUsedMB = int(v.Used / (1024 * 1024))
				metrics.MemoryFreeMB = int(v.Available / (1024 * 1024))
			}
			gpuMetrics = append(gpuMetrics, metrics)
			continue
		}

		// Parse total memory (e.g., "24576 MB" or "24 GB")
		if gpu.Memory != "" {
			memStr := strings.TrimSuffix(gpu.Memory, " MB")
			memStr = strings.TrimSuffix(memStr, "MB")
			if mb, err := strconv.Atoi(strings.TrimSpace(memStr)); err == nil {
				metrics.MemoryTotalMB = mb
			}
		}

		// Parse used memory (e.g., "8192 MB")
		if gpu.MemoryUsed != "" {
			memStr := strings.TrimSuffix(gpu.MemoryUsed, " MB")
			memStr = strings.TrimSuffix(memStr, "MB")
			if mb, err := strconv.Atoi(strings.TrimSpace(memStr)); err == nil {
				metrics.MemoryUsedMB = mb
			}
		}

		// Parse free memory (e.g., "6292 MB"), reported directly by nvidia-smi's
		// memory.free (citadel #833) — not derived from total-used, which would
		// overstate what's actually free. Empty on platforms/detectors that
		// don't report it (e.g. macOS/Metal).
		if gpu.MemoryFree != "" {
			memStr := strings.TrimSuffix(gpu.MemoryFree, " MB")
			memStr = strings.TrimSuffix(memStr, "MB")
			if mb, err := strconv.Atoi(strings.TrimSpace(memStr)); err == nil {
				metrics.MemoryFreeMB = mb
			}
		}

		// Parse temperature (e.g., "72°C")
		if gpu.Temperature != "" {
			tempStr := strings.TrimSuffix(gpu.Temperature, "°C")
			if temp, err := strconv.Atoi(strings.TrimSpace(tempStr)); err == nil {
				metrics.TemperatureCelsius = temp
			}
		}

		// Parse utilization (e.g., "85%")
		if gpu.Utilization != "" {
			utilStr := strings.TrimSuffix(gpu.Utilization, "%")
			if util, err := strconv.ParseFloat(strings.TrimSpace(utilStr), 64); err == nil {
				metrics.UtilizationPercent = util
			}
		}

		gpuMetrics = append(gpuMetrics, metrics)
	}

	return filterVisibleGPUsWithUUIDs(gpuMetrics, c.visibleGPUs, nvidiaSMIUUIDIndex)
}

// collectServiceStatus gathers status for all configured services.
func (c *Collector) collectServiceStatus() []ServiceInfo {
	services := make([]ServiceInfo, 0, len(c.services))
	ctx := context.Background()

	for _, svc := range c.services {
		info := ServiceInfo{
			Name:   svc.Name,
			Type:   svc.Type,
			Port:   svc.Port,
			Status: ServiceStatusStopped,
			Health: HealthStatusUnknown,
		}

		// Check if service is running using docker compose
		if svc.ComposeFile != "" {
			status := c.getDockerComposeStatus(svc.ComposeFile, svc.Name)
			info.Status = status
			if status == ServiceStatusRunning {
				info.Health = HealthStatusOK
			}
		}

		// For LLM services, try to discover loaded models
		if info.Status == ServiceStatusRunning && info.Type == ServiceTypeLLM && info.Port > 0 {
			// Try model discovery based on service name
			serviceType := c.detectLLMServiceType(svc.Name)
			if serviceType != "" {
				if models, err := c.modelDiscovery.DiscoverModels(ctx, serviceType, svc.Port); err == nil {
					info.Models = models
				}
				// Also do a health check
				if health, err := c.modelDiscovery.CheckServiceHealth(ctx, serviceType, svc.Port); err == nil {
					info.Health = health
				}
			}
			// Attach the per-service idle signal for engines we can scrape. The
			// node-routed request fallback (citadel #691) is applied centrally in
			// applyNodeRoutedRequestSignal, after every producer (including this
			// one) has run.
			if idle := c.observeIdle(ctx, svc.Name, svc.Name, svc.Port); idle != nil {
				info.IdleState = idle
			}
		}

		services = append(services, info)
	}

	return services
}

// detectLLMServiceType determines the LLM service type from the service name.
func (c *Collector) detectLLMServiceType(serviceName string) string {
	return EngineTypeFromName(serviceName)
}

// composeWorkspaceEnv exports the node workspace to compose invocations made
// from the status collector. Use the process override when present, otherwise
// the same ~/citadel-node/workspace default the worker resolves. An unresolved
// home yields no entry rather than an empty CITADEL_WORKSPACE.
//
// On a worker started with --workspace, cmd's exportWorkspaceEnv publishes the
// resolved absolute flag value as CITADEL_WORKSPACE at startup
// (aceteam-ai/citadel-cli#2067), so the env override below is exactly the
// workspace the worker's file-operation handlers use -- flag parity without
// this package knowing about the cmd/ flag.
func composeWorkspaceEnv() []string {
	if dir := os.Getenv("CITADEL_WORKSPACE"); dir != "" {
		return []string{"CITADEL_WORKSPACE=" + dir}
	}
	home, err := platform.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return []string{"CITADEL_WORKSPACE=" + filepath.Join(home, "citadel-node", "workspace")}
}

// composeStatusEnv is the environment for the collector's `compose ps`. It
// mirrors the cmd compose env: `compose ps` interpolates the file, so a
// workspace-bind compose (transcribe's :? guard, meeting's :- default) needs
// CITADEL_WORKSPACE (#1783), and every embedded or catalog compose that
// publishes `${CITADEL_*_HOST_PORT}` needs the citadel host-port vars, or
// compose rejects the empty host port and the running service reads as an
// error with no footprint.
func composeStatusEnv() []string {
	env := append(os.Environ(), composeWorkspaceEnv()...)
	return append(env, services.HostPortEnv()...)
}

// getDockerComposeStatus checks if a manifest-declared service is running.
//
// The `ps` output is PROJECT-wide, not file-wide: citadel passes no `-p` (#528)
// and every service compose file shares the default project, so reading "is any
// container up?" out of it reported every declared service as running once any
// one of them ran (#692, observed on the operator CLI surface built on the same
// mistake). compose.ResolveServiceState narrows the output to the services this
// file declares, then falls back to a native-serving probe so a non-container
// service (ollama under systemd) is not misreported as stopped instead.
//
// The heartbeat collector is constructed with Services: nil and reports
// engines through collectManagedEngineStatus (which has always done the
// narrow check). GPU admission's collector (jobs collectNodeStatusForAdmission)
// passes the manifest services, so this path runs on every admitted start.
func (c *Collector) getDockerComposeStatus(composeFile, serviceName string) string {
	// Pass the install-time config env (<name>.env) explicitly: compose
	// interpolates the file even for `ps`, so a ${VAR:?...}-guarded service
	// (claudecode, livekit) would report a false ServiceStatusError on every
	// heartbeat without it.
	// No leading "compose": rt.ComposeCommand supplies the front-end prefix.
	args := append([]string{"-f", composeFile}, compose.EnvFileArgs(composeFile)...)
	args = append(args, "ps", "--format", "json")
	cmd := catalog.SelectContainerRuntime().ComposeCommand(args...)
	cmd.Env = composeStatusEnv()
	output, err := cmd.Output()
	if err != nil {
		return ServiceStatusError
	}

	state := compose.ResolveServiceState(
		output,
		compose.DeclaredServices(composeFile),
		func() bool { return nativesvc.IsNativeServiceServing(serviceName) },
	)
	if state.Running {
		return ServiceStatusRunning
	}
	return ServiceStatusStopped
}

// GetSystemUptime returns the host system uptime in seconds.
func GetSystemUptime() (int64, error) {
	info, err := host.Info()
	if err != nil {
		return 0, err
	}
	return int64(info.Uptime), nil
}

// InferServiceType attempts to determine service type from name.
func InferServiceType(serviceName string) string {
	name := strings.ToLower(serviceName)

	// LLM services
	llmKeywords := []string{"vllm", "ollama", "llamacpp", "llama.cpp", "llamampere", "llm", "inference"}
	for _, keyword := range llmKeywords {
		if strings.Contains(name, keyword) {
			return ServiceTypeLLM
		}
	}

	// Database services
	dbKeywords := []string{"postgres", "mysql", "redis", "mongo", "elasticsearch", "database", "db"}
	for _, keyword := range dbKeywords {
		if strings.Contains(name, keyword) {
			return ServiceTypeDatabase
		}
	}

	return ServiceTypeOther
}

// collectAppStatus queries installed catalog apps for their Docker container status.
func (c *Collector) collectAppStatus() []AppInfo {
	state, err := apps.LoadState()
	if err != nil {
		return nil
	}

	if len(state.Apps) == 0 {
		return nil
	}

	ctx := context.Background()
	runner := apps.ExecRunner{}
	result := make([]AppInfo, 0, len(state.Apps))

	for _, installed := range state.Apps {
		dockerStatus := apps.ContainerStatus(ctx, runner, installed.Name)
		info := AppInfo{
			Name:   installed.Name,
			Status: dockerStatus,
			Port:   installed.HostPort,
		}
		// Attach the per-service idle signal for running inference apps (e.g. a
		// vLLM catalog app holding GPU memory). This is the live heartbeat path:
		// catalog apps are always collected, so the idle signal reaches every
		// heartbeat without any manifest wiring. The engine is discriminated on
		// both the app name and its image (e.g. "vllm/vllm-openai"), since a
		// catalog slug like "llm-server" would not match on name alone.
		// The node-routed request fallback (citadel #691) is applied centrally in
		// applyNodeRoutedRequestSignal, after this producer has run.
		if dockerStatus == "running" && installed.HostPort > 0 {
			if idle := c.observeIdle(ctx, installed.Name, installed.Name+" "+installed.Image, installed.HostPort); idle != nil {
				info.IdleState = idle
			}
		}
		result = append(result, info)
	}

	return result
}

// observeIdle scrapes the idle signal for a serving engine on the given port.
// key is the stable per-service identity used to accumulate idle_seconds across
// calls; hint is a free-text discriminator (name and/or image) used to select
// the metrics dialect. Returns nil when the hint does not map to a scrapeable
// engine or the metrics endpoint could not be read, so callers omit the idle
// fields rather than report a misleading value.
func (c *Collector) observeIdle(ctx context.Context, key, hint string, port int) *IdleState {
	engine := idleEngineType(hint)
	if engine == "" || c.idleTracker == nil {
		return nil
	}
	state, ok := c.idleTracker.Observe(ctx, key, engine, port)
	if !ok {
		return nil
	}
	return &state
}

// idleEngineType maps a service/app name-or-image hint to the metrics dialect
// used for idle detection, or "" when the engine has no scrapeable request
// signal. Only vLLM exposes the Prometheus request counters + running/waiting
// gauges this feature relies on; other engines (ollama, llama.cpp) are skipped
// for now.
func idleEngineType(hint string) string {
	if strings.Contains(strings.ToLower(hint), "vllm") {
		return "vllm"
	}
	return ""
}

// InferServicePort attempts to determine port from service name.
func InferServicePort(serviceName string) int {
	name := strings.ToLower(serviceName)

	// Common default ports. The citadel-owned host ports (services/ports.go)
	// are used for the engines whose host publish citadel controls so status
	// probes hit the actual published port.
	portMap := map[string]int{
		"vllm":          services.VLLMHostPort,
		"ollama":        11434,
		"llamacpp":      services.LlamacppHostPort,
		"llamampere":    services.LlamAmpereHostPort,
		"postgres":      5432,
		"mysql":         3306,
		"redis":         6379,
		"mongo":         27017,
		"elasticsearch": 9200,
	}

	for keyword, port := range portMap {
		if strings.Contains(name, keyword) {
			return port
		}
	}

	return 0
}

// filterVisibleGPUs keeps the metrics whose device index is listed. visible
// nil keeps everything. Entries that are not indexes and cannot be mapped
// match nothing, so an unmappable list under-reports rather than over-reports.
func filterVisibleGPUs(metrics []GPUMetrics, visible []string) []GPUMetrics {
	return filterVisibleGPUsWithUUIDs(metrics, visible, nil)
}

// filterVisibleGPUsWithUUIDs is filterVisibleGPUs that also understands the
// UUID and MIG forms CUDA_VISIBLE_DEVICES may carry. lookup maps a device or
// MIG UUID to its GPU index; it is called only when a non-index entry exists.
func filterVisibleGPUsWithUUIDs(metrics []GPUMetrics, visible []string, lookup func() map[string]int) []GPUMetrics {
	if visible == nil {
		return metrics
	}
	keep := make(map[string]bool, len(visible))
	var uuids map[string]int
	for _, v := range visible {
		v = strings.TrimSpace(v)
		if _, err := strconv.Atoi(v); err == nil {
			keep[v] = true
			continue
		}
		if lookup == nil {
			continue
		}
		if uuids == nil {
			uuids = lookup()
		}
		// A MIG id may carry a "/gi/ci" suffix and a "MIG-" prefix that the
		// listing spells differently; try the plausible spellings.
		base := v
		if i := strings.IndexByte(base, '/'); i >= 0 {
			base = base[:i]
		}
		for _, cand := range []string{v, base, strings.TrimPrefix(base, "MIG-")} {
			if idx, ok := uuids[cand]; ok {
				keep[strconv.Itoa(idx)] = true
				break
			}
		}
	}
	out := make([]GPUMetrics, 0, len(metrics))
	for _, m := range metrics {
		if keep[strconv.Itoa(m.Index)] {
			out = append(out, m)
		}
	}
	return out
}

// parseGPUUUIDIndex reads `nvidia-smi -L` output and maps every GPU and MIG
// device UUID to the index of the GPU it belongs to:
//
//	GPU 0: <name> (UUID: GPU-...)
//	  MIG 1g.5gb Device 0: (UUID: MIG-...)
func parseGPUUUIDIndex(out string) map[string]int {
	m := map[string]int{}
	current := -1
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "GPU ") {
			rest := strings.TrimPrefix(trimmed, "GPU ")
			if i := strings.IndexByte(rest, ':'); i > 0 {
				if n, err := strconv.Atoi(rest[:i]); err == nil {
					current = n
				}
			}
		}
		if current < 0 {
			continue
		}
		if i := strings.Index(trimmed, "UUID: "); i >= 0 {
			id := trimmed[i+len("UUID: "):]
			if j := strings.IndexByte(id, ')'); j >= 0 {
				id = id[:j]
			}
			if id = strings.TrimSpace(id); id != "" {
				m[id] = current
			}
		}
	}
	return m
}

// nvidiaSMIUUIDIndex lists the node's GPUs with `nvidia-smi -L`. Best effort:
// on any failure it returns an empty map, so UUID entries match nothing.
func nvidiaSMIUUIDIndex() map[string]int {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "-L").Output()
	if err != nil {
		return map[string]int{}
	}
	return parseGPUUUIDIndex(string(out))
}
