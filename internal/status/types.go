// Package status provides telemetry collection and HTTP server for node status reporting.
//
// This package implements the node-side of the distributed telemetry system that enables
// real-time visibility into Citadel nodes on the AceTeam Fabric page.
//
// Architecture:
//   - StatusCollector gathers metrics from system, GPU, and services
//   - StatusServer exposes an HTTP endpoint for on-demand queries
//   - Both are used by the heartbeat client for periodic reporting
package status

import (
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/desktop"
	"github.com/aceteam-ai/citadel-cli/internal/heavyslot"
)

// NodeStatus represents the complete status of a Citadel node.
// This is the payload sent in heartbeats and returned from /status endpoint.
type NodeStatus struct {
	// Role is the running worker's startup policy. Legacy/full nodes omit it.
	Role string `json:"role,omitempty"`
	// Cached daemon report. Unknown is explicit null, never false/synced.
	NTPSynced *bool `json:"ntp_synced"`
	// Optional S5 placeholder; nil means no measurement, not zero recordings.
	Recordings    *RecordingsSummary    `json:"recordings,omitempty"`
	Version       string                `json:"version"`
	Timestamp     time.Time             `json:"timestamp"`
	Node          NodeInfo              `json:"node"`
	System        SystemMetrics         `json:"system"`
	MemoryCgroups *MemoryCgroups        `json:"memory_cgroups,omitempty"`
	GPU           []GPUMetrics          `json:"gpu,omitempty"`
	Services      []ServiceInfo         `json:"services,omitempty"`
	Apps          []AppInfo             `json:"apps,omitempty"`
	Capabilities  *NodeCapabilities     `json:"capabilities,omitempty"`
	Desktop       *desktop.Capabilities `json:"desktop,omitempty"`
	// DesktopCapabilities is a flat capability map advertised to the control
	// plane so the server can persist it and the frontend can gate desktop
	// affordances (VNC/screenshot/input/terminal buttons) on a per-node basis.
	// Keys: desktop, vnc, screenshot, input_injection, terminal. Additive and
	// backward-compatible: legacy nodes omit it and are treated as "unknown".
	DesktopCapabilities map[string]bool `json:"desktop_capabilities,omitempty"`
	VNCPort             int             `json:"vnc_port"`
	// Worker carries live job-consumption liveness so the platform can tell a
	// process that is alive & heartbeating from one that is actually draining
	// jobs (issue #548). Additive and back-compatible: omitted on nodes that run
	// no worker loop (pure status/desktop nodes) and on legacy builds.
	Worker *WorkerLiveness `json:"worker,omitempty"`
	// Swap carries model-hotswap activity (citadel-cli#687, #717) so "is this
	// node thrashing?" is answerable from the heartbeat instead of shell access.
	// Additive and back-compatible: omitted whenever no swap manager is wired in
	// (model hotswap disabled via CITADEL_MODEL_HOTSWAP, no config dir, or a
	// legacy build).
	Swap *SwapActivity `json:"swap,omitempty"`
	// Reconcile carries the queryable full-wipe-guard refusal state
	// (citadel-cli#742): a node whose desired-state reconcile pass is being
	// refused by the full-wipe guard (internal/reconcile.Reconciler.
	// RefuseFullWipe) looks green on every other signal -- it heartbeats fine,
	// it just silently stopped converging module state -- so this field is the
	// alarm. Unlike Worker/Swap above (present whenever their subsystem is
	// wired, healthy or not), this is present ONLY while a refusal is
	// currently active; omitted the rest of the time, including on a node that
	// has never hit the guard, so this addition changes no existing heartbeat
	// payload until a node actually enters the refused state. See
	// internal/reconcile.HealthTracker for the throttled-logging half of the
	// same fix, and reconcileHealthFrom (cmd/work.go) for the conversion.
	Reconcile *ReconcileHealth `json:"reconcile,omitempty"`
	// GPUReservations lists active job-scoped GPU VRAM reservations (citadel-cli
	// #832) not yet released — durable evicted_by_job tags in citadel.yaml,
	// extending #577's plain preemption with an auto-restore leg. Surfaced so a
	// scheduler consuming the heartbeat (a future issue, out of scope here) can
	// see which nodes currently hold exclusive reservations and what they are
	// blocking, without shelling into the node. Additive/omitempty: nil on a
	// node with none active, no reservation provider wired, or a legacy build.
	GPUReservations []GPUReservation `json:"gpu_reservations,omitempty"`
	// GPUArbitration lists every manifest service that declares a gpu block
	// or is currently preempted: its priority, whether it may be preempted,
	// the VRAM it reserves and uses (per GPU when known), and, for a
	// preempted service, which service displaced it and why.
	// Additive/omitempty: nil on a node with no gpu blocks or a legacy build.
	GPUArbitration []GPUServiceState `json:"gpu_arbitration,omitempty"`
	// Lanes reports the live activity of the node's bounded execution lanes
	// (citadel-cli#908): how many jobs are queued vs executing per lane, and
	// since when each lane has been fully saturated. It lets a dispatcher see a
	// busy-but-healthy node (one whose lane is at capacity) rather than only
	// reacting after a fast-fail or a queued response. Additive/omitempty: nil on
	// a node with no lanes wired (no worker loop) or a legacy build; a heartbeat
	// consumer that does not know this field is unaffected. Projected from
	// worker.LaneSnapshot by cmd/work.go's laneActivityFrom (internal/status
	// cannot import internal/worker); TestLaneShapeParity pins the two shapes.
	Lanes []LaneActivity `json:"lanes,omitempty"`
	// HeavyRuns reports the host's heavy slot (citadel-cli#2181): how many
	// heavy runs may execute at once and the recent finished runs with their
	// queue wait, peak memory and exit code. Additive/omitempty: nil on a
	// worker without the provider or a legacy build.
	HeavyRuns *HeavyRunActivity `json:"heavy_runs,omitempty"`
	// DocumentParse lists the installed document-parse engines (registry role
	// document_parse, citadel-cli#2298) with their served model, native output
	// format and whether each is running, so the platform can route document
	// parsing by role. Additive/omitempty: nil on a node with none installed or
	// a legacy build.
	DocumentParse []DocumentParseEngine `json:"document_parse,omitempty"`
	// PairingDisplay advertises which surfaces this node can currently render
	// a platform-pushed node:exec pairing code on (citadel-cli#659 P0). Nil
	// means no capability -- the backend's `_node_screen_delivery` falls
	// through to the operator's linked device, exactly as it does on any
	// pre-#659 node. Additive/omitempty; a legacy build, a node with no VT
	// subsystem (container, headless without a console), or a node whose
	// active console is a graphical session all report this as absent. See
	// internal/pairingdisplay.DetectSurfaces for what the probe actually
	// checks (deliberately NOT internal/desktop.DetectCapabilities -- see
	// docs/design-pairing-display.md §2.2/§9.1 for why that signal is the
	// wrong gate for a root systemd worker).
	PairingDisplay *PairingDisplayCapability `json:"pairing_display,omitempty"`
	// Cache carries the durable cache-index attribution (citadel #682 P3,
	// docs/design-cache-ownership.md §9.4): which models are cached where,
	// their sizes, and the out-of-band-drift/legacy-duplicate signals the
	// index's scan metadata records. Additive/omitempty: nil on a node whose
	// cache index was never initialized (any process other than `citadel
	// work`, or a legacy build) -- indistinguishable from a pre-P3 node,
	// which is the correct degradation (see cacheReportFrom, cmd/work.go).
	Cache *CacheReport `json:"cache,omitempty"`
	// NVR carries the nvr module's per-camera self-heal state (citadel-cli
	// #1295): which cameras are recording vs stalled/recovering/offline, and
	// whether the wyze-bridge self-heal monitor restarted the bridge. It lets
	// an owner see a dead camera from the heartbeat without opening the Frigate
	// UI. Additive/omitempty: nil on any node without the nvr module installed
	// (or with self-heal disabled) or a legacy build, so the heartbeat payload
	// is unchanged there. Projected from nvr.Snapshot by cmd/nvr_monitor.go's
	// nvrHealthFrom (internal/status cannot import internal/nvr);
	// TestNVRHealthShapeParity pins the two shapes.
	NVR *NVRHealth `json:"nvr,omitempty"`
	// Radiology carries the radiology module's cached authenticated Orthanc
	// health and its bridge state, absent in this slice (citadel-cli#1304).
	// Fixed tokens only. Additive/omitempty: nil without the module.
	Radiology *RadiologyHealth `json:"radiology,omitempty"`
	// Integrations carries the per-integration health of every bridge this node
	// hosts (citadel-cli#1598). Each entry is integration-health/1 metadata only
	// (no message text, contacts, numbers, or pairing secrets), plus this node's
	// additive self-heal restart counters. Additive/omitempty: nil on a node that
	// declares no integration or a legacy build, so the heartbeat payload is
	// unchanged there. Projected from status.IntegrationMonitor by cmd.
	Integrations []IntegrationHealth `json:"integrations,omitempty"`
	// CI carries the node's CI runner role (citadel-cli#1536, slice S1 of
	// #1532): policy, state, slots, provisioning status and recent per-job
	// facts. Additive/omitempty: nil on a node with no ci-runner module and no
	// slots, or a legacy build, so the heartbeat payload is unchanged there.
	// Projected from cirunner.Snapshot by cmd's ciStatusFrom (internal/status
	// does not import internal/cirunner); TestCIShapeParity pins the shapes.
	CI *CIStatus `json:"ci,omitempty"`
	// BrowserRuntime carries the node's browser runtime (citadel-cli#1766, C8):
	// its state, the pinned image digest and the shared session slots. Counts
	// and states only. Additive/omitempty: nil when no provider is wired.
	BrowserRuntime *BrowserRuntime `json:"browser_runtime,omitempty"`
}

// BrowserRuntime is the heartbeat browser_runtime block. State is one of
// platform's BrowserRuntime* constants; the node advertises the `browser`
// capability tag exactly while it is "ready".
type BrowserRuntime struct {
	State       string `json:"state"`
	ImageDigest string `json:"image_digest,omitempty"`
	SlotsTotal  int    `json:"slots_total"`
	SlotsFree   int    `json:"slots_free"`
}

// CIStatus is the heartbeat ci block.
type CIStatus struct {
	Role    string   `json:"role"`
	Enabled bool     `json:"enabled"`
	Pools   []string `json:"pools,omitempty"`
	Site    string   `json:"site,omitempty"`
	MaxJobs int      `json:"max_jobs"`
	// State is one of active, draining, disabled, unprovisioned, refused,
	// error.
	State        string         `json:"state"`
	Provisioning CIProvisioning `json:"provisioning"`
	Slots        []CISlot       `json:"slots,omitempty"`
	// PauseReasons names the guards holding the role, with the reading
	// behind each. Only the thermal guard sets it so far.
	PauseReasons      []CIPauseReason `json:"pause_reasons,omitempty"`
	LastJobFinishedAt *time.Time      `json:"last_job_finished_at,omitempty"`
	// RecentJobs are the last finished jobs (bounded). A job stays listed
	// across several heartbeats; consumers dedupe by runner_name.
	RecentJobs []CIJobFacts `json:"recent_jobs,omitempty"`
	LastError  string       `json:"last_error,omitempty"`
}

// CIProvisioning says whether the one-time root step has run, and the exact
// command when it has not.
type CIProvisioning struct {
	Status  string `json:"status"`
	Command string `json:"command,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

// CIPauseReason is one guard holding the CI role.
type CIPauseReason struct {
	Guard   string     `json:"guard"`
	Reading string     `json:"reading,omitempty"`
	Since   *time.Time `json:"since,omitempty"`
}

// CISlot is one runner slot.
type CISlot struct {
	ID         string     `json:"id"`
	State      string     `json:"state"`
	Kind       string     `json:"kind"`
	RunnerName string     `json:"runner_name"`
	Labels     []string   `json:"labels,omitempty"`
	VCPU       int        `json:"vcpu"`
	MemoryMB   int        `json:"memory_mb"`
	ArmedAt    time.Time  `json:"armed_at"`
	StartedAt  *time.Time `json:"started_at,omitempty"`
	JobName    string     `json:"job_name,omitempty"`
}

// CIJobFacts is one finished job, the record a savings ledger consumes. It
// mirrors cirunner.JobFacts field for field (minus the supervisor-local
// sequence number); see that type for each field's source.
type CIJobFacts struct {
	RunnerID      int64     `json:"runner_id,omitempty"`
	RunnerName    string    `json:"runner_name"`
	Repo          string    `json:"repo,omitempty"`
	WorkflowRunID int64     `json:"workflow_run_id,omitempty"`
	RunAttempt    int       `json:"run_attempt,omitempty"`
	Job           string    `json:"job,omitempty"`
	JobID         int64     `json:"job_id,omitempty"`
	JobName       string    `json:"job_name,omitempty"`
	Labels        []string  `json:"labels,omitempty"`
	OS            string    `json:"os"`
	Arch          string    `json:"arch"`
	SlotVCPU      int       `json:"slot_vcpu"`
	SlotMemoryMB  int       `json:"slot_memory_mb"`
	SlotKind      string    `json:"slot_kind"`
	StartedAt     time.Time `json:"started_at"`
	FinishedAt    time.Time `json:"finished_at"`
	Conclusion    string    `json:"conclusion"`
}

type RecordingsSummary struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
}

// CacheReport is the heartbeat-facing projection of a cacheindex.Index
// snapshot (citadel #682 P3, design doc §9.4) -- a hand-maintained mirror,
// matching the SwapActivity/GPUReservation/LaneActivity precedent: internal/
// status COULD import the leaf internal/cacheindex without an import cycle,
// but keeping the heartbeat schema owned in one file next to its siblings
// (and the projection, cacheReportFrom, living beside ITS siblings in
// cmd/work.go) is the deliberate, established convention here, not an
// oversight. See cacheReportFrom for the exact field mapping.
type CacheReport struct {
	// ScannedAt is when the index's ReconcileScan last reconciled against
	// disk. Zero/omitted means never on this node (a cache index that has
	// only ever been mutated by Upsert/Remove/MarkUsed, no scan yet) -- NOT
	// "no cache", which is instead the whole *CacheReport being nil.
	ScannedAt time.Time `json:"scanned_at,omitempty"`
	// TotalIndexedBytes sums every live entry's SizeBytes across every
	// cache_dir -- the index's OWN accounting, not a live du.
	TotalIndexedBytes int64 `json:"total_indexed_bytes"`
	// Dirs is the per-cache_dir attribution, one row per cache_dir carrying
	// at least one indexed entry or a measured scan total.
	Dirs []CacheDirReport `json:"dirs,omitempty"`
	// LegacyHFCache reports the pre-#682 duplicate HuggingFace hub cache
	// (design doc §9.3) when the last scan found one worth reporting.
	LegacyHFCache *LegacyCacheReport `json:"legacy_hf_cache,omitempty"`
	// Gc carries P5 disk-pressure GC's own observability (citadel #682 P5,
	// design doc §10.4). Nil when GC is disabled (jobs.CacheGCEnabled()
	// false, the default) or not yet constructed -- indistinguishable from
	// a pre-P5 node, which is the correct degradation.
	Gc *CacheGCReport `json:"gc,omitempty"`
}

// CacheGCReport is the heartbeat-facing projection of a
// jobs.CacheGCReconciler's stats (citadel #682 P5, design doc §10.4) -- a
// hand-maintained mirror of jobs.CacheGCStats, matching the SwapActivity/
// GPUReservation/LaneActivity precedent (internal/status cannot import
// internal/jobs; jobs already imports status). The projection is
// cacheGCReportFrom, cmd/work.go, beside its siblings.
type CacheGCReport struct {
	// Enabled is true once a GC reconciler has been constructed for this
	// process (jobs.CacheGCEnabled()==true at `citadel work` startup) --
	// this field only appears at all when true (see the nil *CacheGCReport
	// case above), so it is somewhat redundant on the wire, but kept
	// explicit so a consumer never has to infer "enabled" from "the object
	// happens to be present".
	Enabled bool `json:"enabled"`
	// LastRunAt is when the most recent GC pass (attempted or skipped) ran.
	// Zero/omitted means GC has never ticked yet on this process.
	LastRunAt time.Time `json:"last_run_at,omitempty"`
	// LastRunReclaimedBytes / TotalReclaimedBytes are the most recent pass's
	// reclaim and this process's running total, respectively.
	LastRunReclaimedBytes int64 `json:"last_run_reclaimed_bytes"`
	TotalReclaimedBytes   int64 `json:"total_reclaimed_bytes"`
	// LastSkipReason names why the most recent pass evicted nothing (e.g.
	// "below_high_water", "no_candidates", "pull_in_flight",
	// "unknown_disk_usage", "runtime_unreachable", "below_low_water") --
	// design doc §10.4: a node stuck at high-water with everything
	// pinned/resident/young must be visible as such, not silent. Empty when
	// the last pass DID evict something.
	LastSkipReason string `json:"last_skip_reason,omitempty"`
}

// CacheDirReport is one cache_dir's attribution within CacheReport.
type CacheDirReport struct {
	// Dir is the cache_dir name (e.g. "huggingface", "llamacpp", "bonsai").
	Dir string `json:"dir"`
	// Family names the on-disk layout at Dir ("hf-hub" | "gguf-dir" | "native").
	Family string `json:"family"`
	// IndexedBytes sums this dir's live entries' SizeBytes.
	IndexedBytes int64 `json:"indexed_bytes"`
	// MeasuredBytes is the last ReconcileScan's measured total for the WHOLE
	// directory. Omitted (zero) when this dir was not measured by the last
	// scan (unreadable, or an operator cache-location override) -- absence
	// means "unknown", never "confirmed zero".
	MeasuredBytes int64 `json:"measured_bytes,omitempty"`
	// UnindexedBytes is max(MeasuredBytes-IndexedBytes, 0) -- the out-of-
	// band-drift/orphan-or-duplicate signal design doc §8.4 promised P3.
	// Omitted when MeasuredBytes is unknown or does not exceed IndexedBytes.
	UnindexedBytes int64 `json:"unindexed_bytes,omitempty"`
	// EntryCount is the number of live index entries in this dir -- lets a
	// consumer tell when Models (below) has been truncated.
	EntryCount int `json:"entry_count"`
	// Models is the per-model attribution, size-descending, capped at
	// maxCacheHeartbeatModelRows (cmd/work.go) so a hoarder cache cannot
	// balloon the heartbeat payload.
	Models []CacheModelReport `json:"models,omitempty"`
}

// CacheModelReport is one cached model/repo's attribution within a
// CacheDirReport.
type CacheModelReport struct {
	// Model is the model/repo id, or a bare filename for a backfilled
	// gguf-dir entry with no known repo.
	Model string `json:"model"`
	// Engine is provenance (who pulled it), not identity -- several engines
	// can share one hf-hub cache_dir.
	Engine string `json:"engine,omitempty"`
	// SizeBytes is this entry's own attributed size.
	SizeBytes int64 `json:"size_bytes"`
	// PulledAt is when this entry was created (a real pull's completion
	// time, or a backfilled entry's file mtime).
	PulledAt time.Time `json:"pulled_at,omitempty"`
	// LastUsed is the most precise "used" signal recorded, zero when unknown
	// (never "never used" -- see cacheindex.Entry.LastUsed's doc comment).
	LastUsed time.Time `json:"last_used,omitempty"`
	// Source is "pull" or "backfill" -- see cacheindex.SourcePull/SourceBackfill.
	Source string `json:"source,omitempty"`
}

// LegacyCacheReport is the durable, aggregated counterpart to
// warnIfLegacyHFCacheExists' per-pull log line (design doc §9.3): a real
// pre-#682 duplicate HuggingFace hub cache this node is still carrying.
type LegacyCacheReport struct {
	// Path is the legacy cache directory (e.g. "~/.cache/huggingface" with
	// $HOME expanded) an operator can remove manually to reclaim space.
	Path string `json:"path"`
	// SizeBytes is the legacy hub-cache subdirectory's size specifically.
	SizeBytes int64 `json:"size_bytes"`
}

// PairingDisplayCapability is the heartbeat-facing pairing-display
// capability (citadel-cli#659 P0). Surfaces is non-empty only when the
// node can render right now; P0 only ever reports ["console"] (the Linux
// VT-text-console mechanism). Later phases may add "pull"/"tui"/"gui".
type PairingDisplayCapability struct {
	Surfaces []string `json:"surfaces"`
}

// HeavyRunActivity is the heartbeat-facing view of the host's heavy slot.
// Recent is oldest first and bounded by heavyslot.JournalLimit. Reason, when
// set, says why Recent could not be read; Recent is then empty, which does
// not mean no heavy run happened.
type HeavyRunActivity struct {
	Slots  int             `json:"slots"`
	Recent []heavyslot.Run `json:"recent,omitempty"`
	Reason string          `json:"reason,omitempty"`
}

// LaneActivity is the heartbeat-facing view of one bounded execution lane
// (citadel-cli#908) -- the "how loaded is this node right now" signal (§4). It
// is a hand-maintained mirror of worker.LaneSnapshot (internal/status cannot
// import internal/worker), same split as SwapActivity/WorkerLiveness; the
// conversion is laneActivityFrom in cmd/work.go.
type LaneActivity struct {
	// Lane names the lane: "unbounded" (manifest/lockfile writers, exec
	// concurrency 1) or "inference" (GPU-bound, exec concurrency = GPU count).
	Lane string `json:"lane"`
	// Queued is the number of jobs claimed and admitted onto this lane but still
	// waiting for a free execution slot.
	Queued int `json:"queued"`
	// Executing is the number of jobs currently inside a handler on this lane.
	Executing int `json:"executing"`
	// ExecCapacity is the lane's execution concurrency (the ceiling on
	// Executing).
	ExecCapacity int `json:"exec_capacity"`
	// BusySince is set the moment Executing first reaches ExecCapacity (the lane
	// is fully saturated) and cleared the moment it drops below -- the literal
	// "busy since T" primitive. Omitted while the lane has spare capacity.
	BusySince *time.Time `json:"busy_since,omitempty"`
}

// GPUReservation describes one active job-scoped GPU VRAM reservation
// (citadel-cli#832): a durable evicted_by_job tag in citadel.yaml that has not
// yet been released. A reservation restores automatically when the reserving
// job releases it, or — if the reserving process crashed instead — at the next
// worker startup. See internal/jobs.ServiceHandler.Reserve / .Release /
// .ReconcileOrphanedReservations for the primitive this projects.
type GPUReservation struct {
	// JobID is the reservation's key, matching the id a future caller (e.g.
	// `model run --exclusive`) passed to Reserve.
	JobID string `json:"job_id"`
	// EvictedServices lists the non-pinned services this reservation durably
	// stopped to free VRAM, in eviction order.
	EvictedServices []string `json:"evicted_services,omitempty"`
}

// WorkerLiveness is the heartbeat-facing view of the job consume loop. It is the
// signal the platform uses to flag a "green but wedged" node -- one whose
// heartbeat keeps flowing from a separate goroutine while the consume loop is
// blocked and draining nothing (issue #548).
//
// Interpreting the fields together (the platform must qualify, not read one in
// isolation):
//   - Consuming==false && InFlight==0  -> WEDGED: the loop stopped polling and
//     nothing is running. Alert.
//   - Consuming==false && InFlight>0   -> possibly a legitimate long job holding
//     the sequential loop; not necessarily wedged.
//   - Consuming==true                  -> healthy; polling recently.
//
// LastJobConsumedAt alone is intentionally ambiguous (naturally stale on an idle
// node with no work), so it is context, not the alarm.
type WorkerLiveness struct {
	// Queues is the worker's live subscribed set, updated after dynamic changes.
	Queues []string `json:"queues,omitempty"`
	// Consuming is true when a poll cycle completed recently (freshness bound).
	Consuming bool `json:"consuming"`
	// LastJobConsumedAt is when a job was most recently pulled off the queue.
	LastJobConsumedAt *time.Time `json:"last_job_consumed_at,omitempty"`
	// LastPollAt is when the consume loop last completed a poll (job or empty).
	LastPollAt             *time.Time `json:"last_poll_at,omitempty"`
	PlatformOKAt           *time.Time `json:"platform_ok_at,omitempty"`
	PlatformFailingSince   *time.Time `json:"platform_failing_since,omitempty"`
	PlatformLastOutcome    string     `json:"platform_last_outcome,omitempty"`
	PlatformLastHTTPStatus int        `json:"platform_last_http_status,omitempty"`
	// RateLimitedSince / LastRetryAfterSeconds mirror worker.WorkerSnapshot: an
	// open platform 429 window, cleared on the next successful API request.
	RateLimitedSince      *time.Time `json:"rate_limited_since,omitempty"`
	LastRetryAfterSeconds int64      `json:"last_retry_after_seconds,omitempty"`
	// InFlight is the number of jobs currently executing in a handler.
	InFlight int64 `json:"in_flight"`
	// Processed / Failed are cumulative since worker start (diagnostic context).
	Processed int64 `json:"processed,omitempty"`
	Failed    int64 `json:"failed,omitempty"`

	// IdentityUnresolved reports that this worker never resolved its Headscale
	// node ID. Such a node is NOT wedged -- it polls, it heartbeats, it serves
	// untargeted work, so every field above reads healthy -- but it declines
	// every target_node-addressed job (citadel-cli#654), which surfaces to the
	// caller as an unexplained dispatch timeout far from the cause. This is the
	// field that explains it, and it is the only one here describing a node that
	// is degraded rather than stuck.
	//
	// Stated positively on purpose: the node's ID is not on this struct at all,
	// and on the /agent snapshot it is `omitempty`, so its absence cannot
	// distinguish a degraded node from an older payload.
	IdentityUnresolved bool `json:"identity_unresolved,omitempty"`

	// PubSubTransport is the transport the node's pub/sub publishes currently
	// use: "websocket" (real-time, healthy) or "http" (the fallback). Empty on
	// nodes with no API-mode client and on legacy builds.
	//
	// It is here because "http" is a FAILURE, not a mode: the HTTP publish
	// fallback misreads the route's ack and always reports failure
	// (citadel-cli#721), so a node on it publishes no durable heartbeat and the
	// platform reads it as offline while every other field above looks healthy.
	// Nothing else distinguishes that node from a working one (issue #723).
	PubSubTransport string `json:"pubsub_transport,omitempty"`
}

// SwapActivity is the heartbeat-facing view of model-hotswap activity
// (citadel-cli#632, #687, #717) — the operator-facing worker.SwapStats
// projected onto the heartbeat. internal/status cannot import internal/worker
// (worker already imports status), so this is a hand-maintained mirror; the
// conversion lives in cmd/work.go (swapStatsFrom), same split as
// WorkerLiveness/workerLivenessFrom above.
//
// Present only when a swap manager is wired on this node (model hotswap on,
// which is the default, AND a config dir resolved); absent entirely otherwise,
// so a hotswap-off heartbeat is unchanged by this field's existence.
type SwapActivity struct {
	// SwapsPerHour counts every swap attempt in the trailing window.
	SwapsPerHour int `json:"swaps_per_hour"`
	// EvictingSwapsPerHour counts only swaps that stopped a resident engine —
	// the subset the swap rate bound (citadel-cli#687) governs.
	EvictingSwapsPerHour int `json:"evicting_swaps_per_hour"`
	// MaxEvictingPerHour is the ceiling in force, so a reader can tell how close
	// to refusing the node is without knowing the build's defaults.
	MaxEvictingPerHour int `json:"max_evicting_per_hour"`
	// Recent holds the most recent swap records, oldest first.
	Recent []SwapRecord `json:"recent,omitempty"`
}

// SwapRecord is one swap this node attempted, mirroring worker.SwapRecord.
//
// Pulled (citadel-cli#835, #717 part 2) mirrors worker.SwapRecord.Pulled's
// tri-state exactly: true (weights fetched), false (resident-cache start), or
// nil/absent (unknown — the engine has no services.EngineCacheDirs mapping).
// See that type's doc comment for the full derivation; this mirror exists
// only because internal/status cannot import internal/worker.
type SwapRecord struct {
	// Backend is the engine swapped in.
	Backend string `json:"backend"`
	// Model is the model it was started for.
	Model string `json:"model,omitempty"`
	// Evicted names the engines stopped to make room, in stop order. Empty when
	// the swap fit in free VRAM.
	Evicted []string `json:"evicted,omitempty"`
	// StartedAt is when the swap began.
	StartedAt time.Time `json:"started_at"`
	// Wait is how long the swap ran before reaching its outcome.
	Wait time.Duration `json:"wait"`
	// Outcome is one of the swap outcome values: "ready", "warming", "failed",
	// "blocked", "rate_limited".
	Outcome string `json:"outcome"`
	// Pulled is the tri-state weights-pull signal. Omitted from JSON when nil
	// (unknown), never coerced to false.
	Pulled *bool `json:"pulled,omitempty"`
}

// ReconcileHealth is the heartbeat-facing mirror of reconcile.HealthState
// (citadel-cli#742). Unlike SwapActivity above, this mirror is not forced by
// an import cycle -- internal/status could import internal/reconcile without
// one -- it follows the same hand-maintained-mirror-plus-conversion
// convention as a deliberate choice, keeping this package's heartbeat types
// free of a dependency on the reconcile engine's own types. The conversion is
// reconcileHealthFrom in cmd/work.go, and the "HealthState/ReconcileHealth"
// subtest of TestSwapShapeParity (cmd/work_test.go) keeps the two struct
// shapes from silently drifting apart.
//
// Present on NodeStatus ONLY while Refused is true (see NodeStatus.Reconcile's
// doc); every field here is therefore non-zero whenever this struct is
// reachable at all.
type ReconcileHealth struct {
	// Refused is always true when this block is present.
	Refused bool `json:"refused"`
	// Reason is the full-wipe guard's error text for the CURRENT (most
	// recent) refused pass.
	Reason string `json:"reason,omitempty"`
	// Since is when the refused streak began (the false->true transition).
	Since time.Time `json:"since,omitempty"`
	// Count is the number of consecutive refused passes since Since.
	Count int `json:"count,omitempty"`
}

// AutoUpdateReport is the heartbeat-facing view of the node's effective
// auto-update policy and most recent update attempt outcome (citadel-cli#1134).
// It rides the heartbeat ENVELOPE (heartbeat.StatusMessage.AutoUpdate), not
// NodeStatus, supplied from a cheap cached snapshot of the running worker via
// the publisher's SetAutoUpdateProvider — the same envelope-provider pattern as
// Stats/SetStatsProvider, so no release lookup or disk op happens on the
// serialization path. internal/status cannot import internal/update (it would
// not be a cycle today, but the hand-mirror convention keeps the heartbeat
// schema owned here beside its siblings), so this is a hand-maintained mirror
// of update.ReportSnapshot; the projection is autoUpdateReportFrom in
// cmd/work.go and TestAutoUpdateShapeParity keeps the two shapes honest.
//
// Semantics a consumer must respect:
//   - ConfiguredEnabled/EffectiveEnabled are boolean|null; null means UNKNOWN
//     (state unreadable/corrupt), which is DISTINCT from a confident disabled.
//   - PolicySource names what decided EffectiveEnabled: persisted|env|flag|dev|
//     opt-out|unknown.
//   - Mode is periodic (a loop is running) or unavailable (no periodic updater
//     in this process).
//   - LatestVersion is the last release THIS node observed, not the platform's
//     current release lookup.
//   - LastResult is one of update's bounded result codes (never_checked/
//     up_to_date/check_failed/download_failed/signature_missing/signature_invalid/
//     platform_not_published/
//     drain_deferred/deferred_busy/apply_failed/apply_not_permitted/
//     restart_pending/restart_failed/manual_update_required/state_corrupt/unknown) — never a
//     raw URL, path, log line, or secret.
//   - The outer heartbeat timestamp remains the observation-freshness signal;
//     LastCheckAt/LastResultAt are RFC3339 UTC, matching that encoding.
//   - SelfUpdate observes install authority independently of preference. An
//     intentionally privileged install may be healthy with auto-update off;
//     the directory and user identities explain its manual-update requirement.
type AutoUpdateReport struct {
	SchemaVersion     int        `json:"schema_version"`
	ConfiguredEnabled *bool      `json:"configured_enabled"`
	EffectiveEnabled  *bool      `json:"effective_enabled"`
	PolicySource      string     `json:"policy_source"`
	Mode              string     `json:"mode"`
	IntervalSeconds   int        `json:"interval_seconds"`
	RunningVersion    string     `json:"running_version"`
	PendingVersion    string     `json:"pending_version,omitempty"`
	RestartRequired   bool       `json:"restart_required"`
	LastCheckAt       *time.Time `json:"last_check_at,omitempty"`
	LatestVersion     string     `json:"latest_version,omitempty"`
	LastResultAt      *time.Time `json:"last_result_at,omitempty"`
	LastResult        string     `json:"last_result"`
	SelfUpdate        string     `json:"self_update,omitempty"`
	InstallDirectory  string     `json:"install_directory,omitempty"`
	BinaryOwner       string     `json:"binary_owner,omitempty"`
	WorkerUser        string     `json:"worker_user,omitempty"`
}

// AppInfo contains information about an installed catalog app.
type AppInfo struct {
	Name   string `json:"name"`
	Status string `json:"status"` // "running", "stopped", "not_found"
	Port   int    `json:"port,omitempty"`

	// Idle usage signal for LLM-serving apps (e.g. a vLLM catalog app holding
	// GPU memory). Populated only for running inference apps whose metrics
	// endpoint could be scraped; omitted otherwise. See IdleState.
	*IdleState

	// Footprint is the live resource footprint (CPU/RAM/VRAM/GPU) of the app's
	// container, populated for running managed apps (citadel #421). Omitted for
	// stopped apps or when stats could not be read. Rides the heartbeat so the
	// platform can spot idle GPU hogs.
	Footprint *ServiceFootprint `json:"footprint,omitempty"`
}

// NodeCapabilities describes the GPU and inference engine capabilities of a node.
//
// The four boolean flags (Console/Desktop/Files/GPU) report what the node
// ACTUALLY supports right now, so the AceTeam Fabric UI can show true
// availability instead of guessing (citadel-cli#324). They are ingested by the
// backend exactly as the keys "console"/"desktop"/"files"/"gpu" inside this
// "capabilities" block (aceteam#4223, PR #4231 — CitadelStatus.capabilityFlags).
//
// They are *bool (pointers) so the field is omitted entirely when never set:
// the backend treats an absent flag as "unknown" (tri-state) rather than false,
// keeping legacy nodes that report no flags backward-compatible. The status
// collector always populates all four on every heartbeat, so live nodes always
// emit concrete true/false values.
type NodeCapabilities struct {
	// CobrowseJobRecovery is the scoped durable-start protocol, advertised only
	// by a live, configured COBROWSE_SESSION adapter. Absence means unsupported.
	CobrowseJobRecovery *bool `json:"cobrowse_job_recovery,omitempty"`

	GPUs       []GPUCapability `json:"gpus,omitempty"`
	Engines    []string        `json:"engines,omitempty"`
	Tags       []string        `json:"tags,omitempty"`
	Hypervisor *HypervisorInfo `json:"hypervisor,omitempty"`

	// AvailableServices lists the serving services/engines this build knows how
	// to deploy after OS and proven hardware-absence filtering. The fabric scheduler uses it to route
	// engine-specific deploys only to capable nodes (aceteam#4483).
	//
	// This is distinct from Engines above:
	//   - AvailableServices = embedded services runnable under host policy,
	//     including unknown GPU evidence and an already-serving adoptable vLLM.
	//     Sorted for deterministic output.
	//   - Engines = engines currently detected/running on the node.
	// Both can overlap in value (e.g. "vllm"); they answer different questions.
	// Emitted under the "available_services" key so it never collides with the
	// top-level NodeStatus.Services (running service instances). The backend does
	// tolerant matching against these keys (aceteam#4483), so advertising the full
	// runnable set (rather than only configured/enabled ones) is the correct first
	// cut. Omitted on legacy builds, which the backend treats as "unknown".
	AvailableServices []string `json:"available_services,omitempty"`

	// JobTypes is the exact sorted set of job types the live worker has
	// registered on this node. It reflects build version, platform, configured
	// workspace/manifest, and permission gates instead of making the control
	// plane infer support from a coarse version threshold. Omitted until the
	// runner is fully constructed, and on legacy builds.
	JobTypes []string `json:"job_types,omitempty"`

	// Real node capability flags (citadel-cli#324). Console = shell/SSH
	// available, Desktop = VNC reachable, Files = node-files filesystem access,
	// GPU = GPU present / inference-capable.
	Console *bool `json:"console,omitempty"`
	Desktop *bool `json:"desktop,omitempty"`
	Files   *bool `json:"files,omitempty"`
	GPU     *bool `json:"gpu,omitempty"`

	// H264 reports whether the node is serving an H.264 desktop video stream
	// over the mesh (citadel-cli#338): ffmpeg, an H.264 encoder and an X display
	// are available AND this process's stream server is running
	// (deskstream.Serving). Clients use it to choose H.264 streaming and fall
	// back to noVNC when absent. Additive to the four flags above (aceteam#4250).
	// A node that could encode but runs no stream server (citadel work mode)
	// reports false here (citadel-cli#2440).
	H264 *bool `json:"h264,omitempty"`

	// H264Capable reports only whether the node could encode H.264 (ffmpeg, an
	// encoder and an X display), whether or not a stream server is running.
	// Informational: clients choose H.264 from H264, never from this.
	H264Capable *bool `json:"h264_capable,omitempty"`

	// H264Gateway reports whether the node serves the H.264 desktop stream
	// through the HTTPS gateway route /desktop/h264 (citadel-cli#501), the
	// transport citadel work uses: the node can encode, a gateway-only stream
	// server is running, and the desktop permission is on. The route takes the
	// same desktop permission and node passcode as /vnc. Independent of H264,
	// which describes the raw mesh port only.
	H264Gateway *bool `json:"h264_gateway,omitempty"`

	// SandboxedModules advertises whether this node can run the generic
	// sandboxed-module runtime (citadel-cli#1288): a container runtime that can
	// enforce the profile's no-network / read-only / cgroup-limited posture for
	// untrusted on-node helpers (extraction, OCR, media probing, archive
	// unpacking). Probed once at startup and injected from cmd via
	// CollectorConfig (internal/status must not import the container runtime /
	// catalog layer, mirroring AppPods/Reservations). A dispatcher uses it to
	// route sandboxed work only to capable nodes; the node-side backstop is the
	// typed jobs.ErrSandboxedModuleUnavailable dispatch refusal. Additive/
	// omitempty: nil on a legacy build or a node with no provider wired.
	SandboxedModules *SandboxedModuleCapability `json:"sandboxed_modules,omitempty"`
}

// SandboxedModuleCapability is the heartbeat view of the node's generic
// sandboxed-module runtime availability (citadel-cli#1288). It is a plain data
// type so internal/status stays free of the container-runtime import; cmd
// projects jobs.SandboxedRuntimeStatus into it.
type SandboxedModuleCapability struct {
	// Available is true when a container runtime is selected, reachable, and can
	// enforce the sandbox profile's cgroup limits.
	Available bool `json:"available"`
	// Reason explains a false Available (empty when Available is true).
	Reason string `json:"reason,omitempty"`
	// Modules optionally lists the sandboxed helper modules whose images are
	// present locally (and therefore runnable). Empty until a registry of
	// sandboxed modules is wired (e.g. by citadel-cli#1264); a dispatcher reads
	// Available alone until then.
	Modules []string `json:"modules,omitempty"`
}

// HypervisorInfo describes a detected hypervisor on the node.
type HypervisorInfo struct {
	Type      string `json:"type"`                 // e.g. "proxmox"
	Version   string `json:"version,omitempty"`    // e.g. "pve-manager/8.2.4/..."
	NodeName  string `json:"node_name,omitempty"`  // this hypervisor node's name
	NodeCount int    `json:"node_count,omitempty"` // total nodes in cluster
	VMCount   int    `json:"vm_count,omitempty"`   // VMs on this node
	CTCount   int    `json:"ct_count,omitempty"`   // containers on this node
}

// GPUCapability describes a single GPU's identity for capability reporting.
type GPUCapability struct {
	Name    string `json:"name"`
	VRAMMb  int    `json:"vram_mb"`
	Tag     string `json:"tag"`
	VRAMTag string `json:"vram_tag"`
}

// NodeInfo contains basic node identification.
type NodeInfo struct {
	Name          string `json:"name"`
	NetworkIP     string `json:"network_ip,omitempty"`   // Preferred: AceTeam Network IP
	TailscaleIP   string `json:"tailscale_ip,omitempty"` // Kept for backwards compatibility
	UptimeSeconds int64  `json:"uptime_seconds"`
}

// SystemMetrics contains system resource utilization.
type SystemMetrics struct {
	// Optional placement signals. Pointers distinguish observed zero from an
	// unavailable source; pressure avg60 values use the kernel's percent unit.
	Load1              *float64 `json:"load1,omitempty"`
	Load1Backend       *float64 `json:"load_1,omitempty"`
	Load5              *float64 `json:"load5,omitempty"`
	Load15             *float64 `json:"load15,omitempty"`
	NCPU               *int     `json:"ncpu,omitempty"`
	PSICPUSomeAvg60    *float64 `json:"psi_cpu_some_avg60,omitempty"`
	PSICPUSomeAvg10    *float64 `json:"psi_cpu_some_avg10,omitempty"`
	PSIIOSomeAvg60     *float64 `json:"psi_io_some_avg60,omitempty"`
	PSIIOFullAvg60     *float64 `json:"psi_io_full_avg60,omitempty"`
	PSIMemorySomeAvg60 *float64 `json:"psi_mem_some_avg60,omitempty"`
	PSIMemorySomeAvg10 *float64 `json:"psi_mem_some_avg10,omitempty"`
	PSIMemoryFullAvg10 *float64 `json:"psi_mem_full_avg10,omitempty"`
	SwapUsedGB         *float64 `json:"swap_used_gb,omitempty"`
	SwapTotalGB        *float64 `json:"swap_total_gb,omitempty"`
	SwapInKBps         *float64 `json:"swap_in_kbps,omitempty"`
	SwapOutKBps        *float64 `json:"swap_out_kbps,omitempty"`
	CPUIOWaitPercent   *float64 `json:"cpu_iowait_percent,omitempty"`
	// CPUPercentInterval is the busy share of all CPUs averaged over the
	// window since an earlier collection (normally the previous heartbeat),
	// from /proc/stat counters. CPUPercent stays a short instantaneous sample
	// for display. Absent on the first collection and on non-Linux hosts.
	CPUPercentInterval *float64 `json:"cpu_percent_interval,omitempty"`
	CPUPercent         float64  `json:"cpu_percent"`
	MemoryUsedGB       float64  `json:"memory_used_gb"`
	MemoryTotalGB      float64  `json:"memory_total_gb"`
	MemoryPercent      float64  `json:"memory_percent"`
	// MemoryAvailableGB is RAM available for programs to allocate (gopsutil's
	// kernel-computed "available", e.g. Linux MemAvailable — it already
	// accounts for reclaimable page cache, unlike a naive total-used).
	// This is the number the routing gate needs (citadel #833): the incident
	// that motivated it was a node with plenty of free VRAM but ~0 free RAM
	// (a CPU-offloaded text encoder needing ~19GB RAM), OOM-killed because
	// nothing surfaced RAM headroom for scheduling to gate on. Zero when
	// unavailable (no fabricated value), matching the sibling fields above.
	MemoryAvailableGB float64 `json:"memory_available_gb"`
	DiskUsedGB        float64 `json:"disk_used_gb"`
	DiskTotalGB       float64 `json:"disk_total_gb"`
	DiskPercent       float64 `json:"disk_percent"`
	// DiskAvailableGB is free space on the root filesystem (gopsutil's Free),
	// the same "/" mount the sibling Disk* fields above already measure.
	// Zero when unavailable, matching the sibling fields.
	DiskAvailableGB float64 `json:"disk_available_gb"`
}

// GPUMetrics contains GPU utilization information.
type GPUMetrics struct {
	Index         int    `json:"index"`
	Name          string `json:"name"`
	MemoryUsedMB  int    `json:"memory_used_mb,omitempty"`
	MemoryTotalMB int    `json:"memory_total_mb,omitempty"`
	// MemoryFreeMB is free VRAM as reported directly by nvidia-smi's
	// memory.free query (citadel #833; platform.GPUInfo.MemoryFree). It is
	// deliberately NOT MemoryTotalMB-MemoryUsedMB: nvidia-smi reserves memory
	// that counts against neither, so a derived value systematically
	// overstates what's actually free — the wrong direction of error for a
	// signal meant to prevent an OOM/placement mistake. Omitted when unknown
	// (e.g. macOS/Metal, which does not report it).
	//
	// Zero is ambiguous by construction (0 = "genuinely no free VRAM" OR
	// "unset/unknown"), same as MemoryUsedMB/MemoryTotalMB's existing
	// omitempty convention on this struct. A consumer that must distinguish
	// "full GPU" from "no signal" needs to gate on MemoryTotalMB>0 as well
	// (internal/jobs.freeVRAMBytes already does, treating <=0 as "fall back
	// to the derived total-used value" for exactly this reason).
	MemoryFreeMB       int     `json:"memory_free_mb,omitempty"`
	UtilizationPercent float64 `json:"utilization_percent,omitempty"`
	TemperatureCelsius int     `json:"temperature_celsius,omitempty"`
	Driver             string  `json:"driver,omitempty"`
	// Unified is true for an Apple Silicon integrated GPU that shares one
	// unified memory pool with the CPU (citadel-cli#1042). When set, the
	// Memory*MB fields report the SYSTEM's total/used/available RAM (the actual
	// shared pool) rather than dedicated VRAM. Consumers that must distinguish
	// dedicated VRAM from a shared pool gate on this flag.
	Unified bool `json:"unified,omitempty"`
	// Cores is the GPU core count for an Apple Silicon integrated GPU
	// (system_profiler's "Total Number of Cores:"). Zero for a discrete GPU or
	// when unknown.
	Cores int `json:"cores,omitempty"`
}

// ServiceInfo contains information about a running service.
type ServiceInfo struct {
	Name   string   `json:"name"`
	Type   string   `json:"type"`   // "llm", "database", "other"
	Status string   `json:"status"` // "running", "stopped", "error"
	Port   int      `json:"port,omitempty"`
	Health string   `json:"health,omitempty"` // "healthy", "unhealthy", "unknown"
	Models []string `json:"models,omitempty"` // For LLM services

	// ModelLicense is the license the serving engine's own /info endpoint
	// reported for the model it is currently serving (citadel-cli#1007 --
	// OmniVoice's checkpoint is CC-BY-NC, unlike kokoro's Apache-2.0
	// Kokoro-82M, so this is worth surfacing rather than assuming every TTS
	// backend is uniformly safe to use commercially). Additive and omitempty:
	// absent when no engine has reported one this process, which is the
	// pre-#1007 heartbeat shape byte-for-byte. Populated via
	// RecordModelLicense/ModelLicenseFor (model_license.go), a process-local,
	// unpersisted log mirroring request_recorder.go's requestLog.
	ModelLicense string `json:"model_license,omitempty"`

	// ImageTag and Device report which build of a serving engine is actually
	// running and on what compute device, read from the running container's
	// resolved image (aceteam-ai/citadel-cli#1269 for TEI: ImageTag "86-1.6" /
	// Device "cuda" on a GPU node, "cpu-1.6" / "cpu" on a CPU node). This answers
	// "is this node embedding on the GPU?" without shell access. Additive and
	// omitempty: absent when the producer did not resolve them (the pre-#1269
	// heartbeat shape byte-for-byte). Device is "cpu" or "cuda".
	ImageTag string `json:"image_tag,omitempty"`
	Device   string `json:"device,omitempty"`

	// Idle usage signal for running LLM services. Populated only when the
	// service is a running inference engine whose metrics endpoint could be
	// scraped; omitted otherwise. Promotes idle/idle_seconds/last_request_at
	// to the top level of the JSON object. See IdleState.
	*IdleState

	// Footprint is the live resource footprint (CPU/RAM/VRAM/GPU) of the
	// service's container, populated for running managed services (citadel
	// #421). Omitted when stats could not be read. Rides the heartbeat so the
	// platform can spot a heavy-and-idle eviction candidate.
	Footprint *ServiceFootprint `json:"footprint,omitempty"`

	// Pinned reports whether this service is in the node's pinned_services
	// allowlist and therefore NEVER preemptible to make room for another deploy
	// (citadel-cli#577). Omitted (false) for preemptible services — the default.
	// The platform reads this to show pinned vs preemptible per node.
	Pinned bool `json:"pinned,omitempty"`

	// ExternalUnit names the host systemd unit owning this engine's process when
	// citadel did NOT start it (e.g. "ollama.service"). It is the allowlist key
	// and stop/start target for job-scoped reservations (citadel-cli#2368):
	// units absent from the node's evictable_external_units are never touched.
	// Omitted for ordinary citadel-managed services.
	ExternalUnit string `json:"external_unit,omitempty"`

	// External reports that this engine is managed outside citadel even when no
	// single unit owns it (ExternalUnit is then empty because matching processes
	// span more than one host unit). Such an engine must stay out of managed
	// preemption/reservation: citadel did not start it and cannot name a safe
	// stop/start target. Omitted for ordinary citadel-managed services.
	External bool `json:"external,omitempty"`

	// Resident reports whether an installed serving engine's model is currently
	// loaded and serving (container up) as opposed to merely installed-and-
	// swappable (container stopped). Populated ONLY when model hotswap is enabled
	// (CITADEL_MODEL_HOTSWAP, citadel-cli#632); nil otherwise, so the omitempty on
	// this *bool keeps the flag-off heartbeat byte-identical. nil = residency not
	// tracked; true = resident; false = installed but not resident (a swap-in
	// candidate resolve_fabric_target may route to and let the node swap in).
	Resident *bool `json:"resident,omitempty"`

	// VRAMEstimateMB is the approximate GPU memory (MB) this engine's model
	// occupies (running) or would occupy (stopped) when resident. Populated only
	// under model hotswap (citadel-cli#632) so the platform can reason about swap
	// fit: the live footprint VRAM for a running engine, else a coarse per-engine
	// estimate. Omitted (0) when unknown or hotswap off.
	VRAMEstimateMB int `json:"vram_estimate_mb,omitempty"`

	// Readiness is a four-valued lifecycle/protocol classification, PURELY
	// ADDITIVE to Status/Health (citadel-cli#684): one of ReadinessDown,
	// ReadinessStarting, ReadinessReady, ReadinessUnhealthy. Status and Health
	// keep their pre-#684 values byte-for-byte for every case that was already
	// classified correctly -- Readiness exists because "up but not serving yet"
	// (a loading vLLM/TEI) previously had no honest lifecycle name of its own and
	// either vanished from the heartbeat entirely or was indistinguishable from a
	// fully stopped/never-installed engine. Omitted when the producer performed
	// no readiness classification (e.g. the collectRunningEmbeddedServices
	// backstop, which runs no probe at all) -- omission means "not evaluated",
	// never "down".
	Readiness string `json:"readiness,omitempty"`

	// ProbedAt is when the live readiness probe that produced Readiness last
	// ran. nil when Readiness was derived without a live protocol probe (e.g.
	// the installed-but-not-running disk branch, collectInstalledEngines) or
	// when Readiness itself is unset. This is the expiry marker the issue calls
	// out: without it a stale Readiness value from a paused heartbeat has
	// nothing marking it as old.
	ProbedAt *time.Time `json:"probed_at,omitempty"`

	// Reason is a short, stable string explaining why Readiness holds its
	// current value, e.g. "model discovery probe timed out after 2s" or
	// "installed_not_running". Omitted when Readiness is unset.
	Reason string `json:"reason,omitempty"`

	// SwapBlocked reports whether this installed-but-stopped engine failed one
	// of the hotswap honesty preflight checks (image present / weights present
	// / disk headroom -- citadel-cli#683) and must therefore NOT be treated as
	// a fast warm-on-demand candidate despite being "installed" on disk (a
	// compose YAML materialized). Omitted (false) when every check passes --
	// the default, and byte-identical to pre-#683 behavior for the healthy
	// case thanks to omitempty. See collectInstalledEngines/swap_preflight.go.
	SwapBlocked bool `json:"swap_blocked,omitempty"`

	// SwapBlockedReason names which preflight check failed when SwapBlocked is
	// true: "image_missing" (docker/podman has no local image for this engine
	// -- e.g. Docker GC'd it under disk pressure while the compose YAML
	// survived, the citadel-cli#683 incident), "weights_missing" (the
	// engine's canonical cache directory, services.EngineCacheDirs, has no
	// weights on disk), "disk_pressure" (free disk headroom is below the
	// safety threshold, so even a from-scratch pull would be unsafe to
	// attempt), "gpu_unsupported" (the GPU is known not to meet the engine's
	// compute capability) or "gpu_capability_unknown" (that capability could
	// not be read for an engine that requires one). Omitted when SwapBlocked is false. Deliberately does NOT
	// reuse Reason above: Reason already means "why is Readiness down" and
	// "installed_not_running" is its correct HAPPY-PATH value for a stopped,
	// genuinely swappable engine -- overloading it with a failure reason would
	// make the happy and blocked cases indistinguishable by string alone.
	SwapBlockedReason string `json:"swap_blocked_reason,omitempty"`

	// ImagePullRequired reports whether this installed-but-stopped engine's
	// effective image is pinned by digest but absent from the local image
	// store, so its FIRST swap pays a one-time fetch (citadel-cli#2240). It is
	// deliberately NOT a block: the engine is still advertised as a
	// warm-on-demand candidate with its normal VRAM estimate, because the swap
	// pulls the image before evicting anything. The platform uses this marker
	// to tell a genuinely fast swap from one whose first attempt also has to
	// download the engine image. Omitted when false, so the pre-#2240 payload
	// for a present image is byte-identical.
	ImagePullRequired bool `json:"image_pull_required,omitempty"`
}

// HealthResponse is the response for /health endpoint.
type HealthResponse struct {
	Status  string `json:"status"` // "ok", "degraded", "unhealthy"
	Version string `json:"version"`
}

// ServiceType constants for service classification.
const (
	ServiceTypeLLM       = "llm"
	ServiceTypeEmbedding = "embedding"
	ServiceTypeDatabase  = "database"
	ServiceTypeOther     = "other"
)

// ServiceStatus constants for service state.
const (
	ServiceStatusRunning = "running"
	ServiceStatusStopped = "stopped"
	ServiceStatusError   = "error"
)

// HealthStatus constants for health checks.
const (
	HealthStatusOK        = "ok"
	HealthStatusDegraded  = "degraded"
	HealthStatusUnhealthy = "unhealthy"
	HealthStatusUnknown   = "unknown"
	// HealthStatusStarting means the service's container is UP but the service
	// is not answering yet: a serving engine still loading weights, a TEI whose
	// /health is not yet 200. Status is still "running" (the container really is
	// running, which is what SERVICE_STATUS reports), so the node no longer
	// under-reports a service it was just told to start (aceteam#7148). Consumers
	// that need READINESS, for example the platform's TEI embedding-node resolver,
	// must gate on this health value, not on Status alone.
	HealthStatusStarting = "starting"
)

// Readiness constants (citadel-cli#684). Four-valued, purely additive to
// Status/Health (see ServiceInfo.Readiness):
//   - ReadinessDown:      no container and no process.
//   - ReadinessStarting:  lifecycle up, protocol probe not passing yet.
//   - ReadinessReady:     serving the declared models now.
//   - ReadinessUnhealthy: lifecycle up, probe failing past a threshold.
const (
	ReadinessDown      = "down"
	ReadinessStarting  = "starting"
	ReadinessReady     = "ready"
	ReadinessUnhealthy = "unhealthy"
)

// StatusVersion is the current version of the status payload format.
const StatusVersion = "1.0"
