// Package heartbeat provides periodic status reporting to the AceTeam control plane.
//
// This file implements Redis-based status publishing for real-time UI updates
// and reliable status processing via Redis Streams.
//
// Architecture (durable write first; see APIPublisher.publishMessage for why):
//
//	Citadel Node                                Redis
//	┌─────────────┐    XADD node:status:stream ┌─────────────┐
//	│   Redis     │ ────────────────────────▶  │  Streams    │ → Python Worker (durable)
//	│  Publisher  │                            └─────────────┘
//	│   (30s)     │    PUBLISH node:status:X   ┌─────────────┐
//	│             │ ────────────────────────▶  │  Pub/Sub    │ → Real-time UI (best effort)
//	└─────────────┘                            └─────────────┘
package heartbeat

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/machineclone"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/pulse"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/redis/go-redis/v9"
)

// nodeIDPattern validates node IDs to prevent injection attacks.
// Only allows alphanumeric characters, hyphens, underscores, and dots.
var nodeIDPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)

// StatusMessage is the payload published to Redis for status updates.
type StatusMessage struct {
	Version         string `json:"version"`
	Timestamp       string `json:"timestamp"`
	NodeID          string `json:"nodeId"`
	HeadscaleNodeID string `json:"headscaleNodeId,omitempty"`
	// StableNodeID is the durable machine-convergent identity fingerprint
	// ("sha256:<hex>"); the backend maps it to the current node id to rebind
	// capabilities across a churn (#1235). Inert until the backend consumes it.
	StableNodeID string `json:"stableNodeId,omitempty"`
	// Machine is the clone-detection block (citadel-cli#2432): this machine's
	// fingerprint, a per-process instance id and whether it still matches the
	// machine that enrolled. Omitted when the caller supplies none.
	Machine     *machineclone.Report `json:"machine,omitempty"`
	DeviceCode  string               `json:"deviceCode,omitempty"`
	Status      *status.NodeStatus   `json:"status"`
	Permissions *PermissionState     `json:"permissions,omitempty"`
	// Stats is the compact Fabric Pulse block (GPU + inference internals,
	// citadel-cli#587). Optional and versioned: legacy backends ignore it,
	// legacy nodes omit it. Read from the pulse collector's cache via
	// SetStatsProvider — never collected inline on the heartbeat path.
	Stats *pulse.StatsBlock `json:"stats,omitempty"`

	// AgentVersion is the citadel-cli binary version (e.g. "v2.75.0"), reported
	// so the backend can persist fabric_node_status.agent_version on every
	// heartbeat. This is the reliable version telemetry path: the separate
	// node-state (ActualState) report also carries the version but lands
	// unreliably (aceteam#5819), whereas the heartbeat writes the node status
	// row unconditionally every 30s. Omitted (empty) on builds/paths that do
	// not wire it, which the backend treats as "unknown" and never overwrites a
	// known-good value with. Distinct from Version above, which is the wire
	// protocol version ("1.0").
	AgentVersion string `json:"agentVersion,omitempty"`

	// AutoUpdate is the versioned effective-auto-update-policy + last-attempt
	// report (citadel-cli#1134), supplied from a cheap cached snapshot of the
	// running worker via SetAutoUpdateProvider. Additive and omitempty: nil on a
	// process with no updater wired (non-owner/monitor-only) and on legacy
	// nodes/backends, so a heartbeat without it is byte-unchanged. Backends
	// ingest with extra=ignore, so an unknown field is inert. Both transports
	// (redis.go here, api.go) emit the identical block.
	AutoUpdate *status.AutoUpdateReport `json:"auto_update,omitempty"`
	// ControlTLS is the serving control listener's loaded public certificate.
	// API-mode durable transport binds this payload through the platform relay's
	// existing HMAC envelope. This field is not a device-origin signature.
	ControlTLS *status.ControlTLSReport `json:"control_tls,omitempty"`
	// DeclaredSessions summarizes the agent sessions this node supervises
	// (#1177), from the reconciler's last pass. Nil when there are none. It
	// carries names and lifecycle state, never argv, paths, environment or
	// console output.
	DeclaredSessions *declaredsession.Report `json:"declared_sessions,omitempty"`
}

// PermissionState mirrors config.Permissions for the heartbeat payload.
// Kept separate to avoid coupling the heartbeat wire format to the config package.
type PermissionState struct {
	Browser          bool                 `json:"browser"`
	ContainerHost    bool                 `json:"container_host"`
	ExpiresAt        map[string]time.Time `json:"expires_at,omitempty"`
	Console          bool                 `json:"console"`
	Desktop          bool                 `json:"desktop"`
	DesktopReadiness *DesktopReadiness    `json:"desktop_readiness,omitempty"`
	Files            bool                 `json:"files"`
	Services         bool                 `json:"services"`
	SSH              bool                 `json:"ssh"`
	Shell            bool                 `json:"shell"`

	// HasPasscode reports whether the node currently has a passcode set
	// (config.Permissions.HasPasscode), NOT the hash or plaintext itself
	// (citadel #758). Without this, a remote controller (dashboard/MCP) can
	// only infer "is a passcode set" from its own dispatch history, which
	// goes stale the moment a passcode is set/cleared directly on the node
	// (`citadel passcode set`, #755) or out of band. No omitempty: false is
	// the meaningful "not set" state, not an absent field — same as the
	// other capability bools in this struct.
	HasPasscode bool `json:"has_passcode"`

	// Applied is the permission set the running process has actually installed.
	// The top-level booleans are persisted intent and can change while a worker
	// is running. Consumers must compare them with Applied before claiming a
	// restart-bound surface is live. Omitted by legacy publishers that cannot
	// distinguish configured from applied state.
	Applied *AppliedPermissionState `json:"applied,omitempty"`
}

// DesktopReadiness describes whether the current Desktop grant has a display
// and VNC upstream. Reason contains only a local diagnostic, never a path.
type DesktopReadiness struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// AppliedPermissionState is the permission snapshot enforced by the running
// worker. Shell is refreshed dynamically and can advance without a restart;
// listener and handler-registration gates remain at their startup values.
type AppliedPermissionState struct {
	Console  bool `json:"console"`
	Desktop  bool `json:"desktop"`
	Browser  bool `json:"browser"`
	Files    bool `json:"files"`
	Services bool `json:"services"`
	SSH      bool `json:"ssh"`
	Shell    bool `json:"shell"`
}

// RedisPublisher publishes node status to Redis for real-time updates and reliable processing.
type RedisPublisher struct {
	client          *redis.Client
	redisURL        string // For debug logging
	nodeID          string
	headscaleNodeID string // Headscale numeric node ID (e.g., "758")
	stableNodeID    string // durable machine-convergent identity fingerprint (#1235)
	machine         *machineclone.Report
	agentVersion    string // citadel-cli binary version, reported as agent_version
	interval        time.Duration
	collector       *status.Collector

	// deviceCode and onStatusFns are protected by mu since both can be read
	// or written after the publish loop has started (deviceCode after auth;
	// onStatusFns in principle, though every production SetOnStatus call
	// registers before Start(ctx) -- see SetOnStatus).
	mu         sync.RWMutex
	deviceCode string

	// Redis key names
	pubSubChannel string // For real-time UI updates
	streamName    string // For reliable processing

	// Debug callback (optional)
	debugFunc func(format string, args ...any)

	// Log callback (optional, for TUI mode)
	logFn func(level, msg string)

	// permissions is included in heartbeats so the web UI knows which capabilities
	// the operator has enabled. Set via SetPermissions (a one-time snapshot) or,
	// preferably, SetPermissionsProvider (re-read every publish). See
	// SetPermissionsProvider for why the snapshot form goes stale.
	permissions *PermissionState

	// permissionsFn, when set, is called fresh on every publish instead of
	// reading the static permissions snapshot above. See SetPermissionsProvider.
	permissionsFn func() *PermissionState

	// heartbeatCount tracks heartbeats to trigger keep-alive every 60s
	heartbeatCount int

	// lastRefusalStatus is the authorization status already alerted for this
	// refusal episode. Zero means no alert is currently active, so a recovery
	// re-arms the alert for a later episode without logging every publish.
	lastRefusalStatus int

	// pubSubHealth rate-limits the log noise from a failing best-effort
	// pub/sub publish while keeping a sustained outage visible (#722).
	pubSubHealth pubSubHealth

	// onStatusFns, when non-empty, are each invoked with every freshly
	// collected status after a successful COLLECTION, before that status is
	// PUBLISHED (see publishStatus: collect -> run onStatusFns -> publish).
	// Multiple independent reconcilers (the config-gated auto-stop reconciler,
	// citadel #416; the dynamic inference-queue reconciler, citadel #612) share
	// this ONE heartbeat collection instead of each registering their own
	// poller, so enabling one adds no extra docker/nvidia-smi sweep. Because
	// callbacks run BEFORE publish, a slow callback delays the heartbeat itself
	// -- which is why #612's reconciler dispatches its own probe via `go`
	// rather than blocking here. See SetOnStatus.
	onStatusFns []func(*status.NodeStatus)

	// statsFn, when set, returns the latest cached Fabric Pulse stats block
	// (citadel-cli#587). It is a cache read — it must never block or error —
	// and may return nil (no stats field on that heartbeat). Optional.
	statsFn func() *pulse.StatsBlock

	// autoUpdateFn, when set, returns the latest cached auto-update report
	// (citadel-cli#1134). Like statsFn it is a pure cache read — no release
	// lookup, no disk op — and may return nil (no auto_update field on that
	// heartbeat). Optional.
	autoUpdateFn func() *status.AutoUpdateReport

	declaredSessionsFn func() *declaredsession.Report

	// markerDir, when non-empty, is where the cross-process heartbeat
	// freshness marker is written after every publish attempt (#726; see
	// marker.go). Empty (the default, including in every test in this
	// package) means "do not write a marker" -- this package does not import
	// internal/platform and resolve a default itself (same standalone
	// convention as internal/mesh and internal/config's LoadEnergy/SaveEnergy,
	// which take a configDir parameter rather than resolving one), so a
	// caller that wants the marker written must set RedisPublisherConfig.MarkerDir
	// explicitly (cmd/work.go passes network.GetNodeConfigDir()).
	markerDir string
}

// SetStatsProvider registers the Fabric Pulse cached-stats reader
// (pulse.Collector.Latest). The heartbeat attaches whatever the cache holds;
// it never triggers collection itself, so a wedged collector degrades to a
// heartbeat without stats, not a late heartbeat.
func (p *RedisPublisher) SetStatsProvider(fn func() *pulse.StatsBlock) {
	p.statsFn = fn
}

// SetAutoUpdateProvider registers the cheap cached auto-update report reader
// (citadel-cli#1134). The heartbeat attaches whatever the cache holds on each
// publish; the reader must never block, error, perform a release lookup, or
// touch disk. Mirrors SetStatsProvider's envelope-provider contract.
func (p *RedisPublisher) SetAutoUpdateProvider(fn func() *status.AutoUpdateReport) {
	p.autoUpdateFn = fn
}

// SetDeclaredSessionsProvider registers the reconciler's cached report reader.
// Same contract as SetAutoUpdateProvider: a memory read that never blocks.
func (p *RedisPublisher) SetDeclaredSessionsProvider(fn func() *declaredsession.Report) {
	p.declaredSessionsFn = fn
}

// SetOnStatus registers a callback invoked with each collected status. Used to
// drive the config-gated auto-stop-when-idle reconciler (citadel #416) and the
// dynamic inference-queue reconciler (citadel #612). May be called more than
// once -- callbacks accumulate (fan out) rather than replacing each other, so
// independent reconcilers can each register without clobbering the others.
// Every production call site registers before Start(ctx) is called;
// registering concurrently with a running publish loop is safe (mu-guarded)
// but not a supported pattern to rely on for ordering.
func (p *RedisPublisher) SetOnStatus(fn func(*status.NodeStatus)) {
	if fn == nil {
		return
	}
	p.mu.Lock()
	p.onStatusFns = append(p.onStatusFns, fn)
	p.mu.Unlock()
}

// RedisPublisherConfig holds configuration for the Redis status publisher.
type RedisPublisherConfig struct {
	// RedisURL is the Redis connection URL
	RedisURL string

	// RedisPassword is the Redis password (optional)
	RedisPassword string

	// NodeID is the node identifier (typically hostname or Headscale node name)
	NodeID string

	// HeadscaleNodeID is the Headscale numeric node ID (e.g., "758").
	// When set, included in heartbeat messages so the Python worker can skip
	// the Headscale hostname-to-ID lookup.
	HeadscaleNodeID string
	// StableNodeID is the durable machine-convergent identity fingerprint (#1235).
	StableNodeID string
	// Machine is the clone-detection block sent on every heartbeat (#2432).
	Machine *machineclone.Report

	// DeviceCode is the device authorization code for config lookup (optional)
	DeviceCode string

	// AgentVersion is the citadel-cli binary version (e.g. "v2.75.0"), included
	// in every heartbeat so the backend can persist the node's agent_version.
	// Optional: empty means "unknown" and the backend never overwrites a
	// known-good value with it.
	AgentVersion string

	// Interval is the time between status publishes (default: 30s)
	Interval time.Duration

	// ChannelOverride overrides the default pub/sub channel name (for debugging)
	// If empty, uses "node:status:{NodeID}"
	ChannelOverride string

	// DebugFunc is an optional callback for debug logging
	DebugFunc func(format string, args ...any)

	// LogFn is an optional callback for logging (if nil, prints to stdout)
	LogFn func(level, msg string)

	// MarkerDir, when set, is where the cross-process heartbeat freshness
	// marker is written after every publish attempt so `citadel status` can
	// read it (citadel-cli#726). Callers pass network.GetNodeConfigDir(); left
	// empty (as every test in this package does), no marker is written.
	MarkerDir string
}

// NewRedisPublisher creates a new Redis status publisher.
func NewRedisPublisher(cfg RedisPublisherConfig, collector *status.Collector) (*RedisPublisher, error) {
	if cfg.Interval == 0 {
		cfg.Interval = 30 * time.Second
	}

	// Validate NodeID to prevent injection attacks
	if cfg.NodeID != "" && !nodeIDPattern.MatchString(cfg.NodeID) {
		return nil, fmt.Errorf("invalid node ID: must be 1-64 alphanumeric characters, hyphens, underscores, or dots")
	}

	// Parse Redis URL
	opts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse Redis URL: %w", err)
	}

	if cfg.RedisPassword != "" {
		opts.Password = cfg.RedisPassword
	}

	client := redis.NewClient(opts)

	// Determine pub/sub channel name
	pubSubChannel := cfg.ChannelOverride
	if pubSubChannel == "" {
		pubSubChannel = fmt.Sprintf("node:status:%s", cfg.NodeID)
	}

	return &RedisPublisher{
		client:          client,
		redisURL:        cfg.RedisURL,
		nodeID:          cfg.NodeID,
		headscaleNodeID: cfg.HeadscaleNodeID,
		stableNodeID:    cfg.StableNodeID,
		machine:         cfg.Machine,
		agentVersion:    cfg.AgentVersion,
		deviceCode:      cfg.DeviceCode,
		interval:        cfg.Interval,
		collector:       collector,
		pubSubChannel:   pubSubChannel,
		streamName:      "node:status:stream",
		debugFunc:       cfg.DebugFunc,
		logFn:           cfg.LogFn,
		markerDir:       cfg.MarkerDir,
	}, nil
}

// debug logs a message if debug function is configured
func (p *RedisPublisher) debug(format string, args ...any) {
	if p.debugFunc != nil {
		p.debugFunc(format, args...)
	}
}

// log outputs a message - uses logFn callback if set, otherwise prints to stdout.
func (p *RedisPublisher) log(level, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if p.logFn != nil {
		p.logFn(level, msg)
	} else {
		fmt.Printf("%s\n", msg)
	}
}

// Start begins publishing status periodically to Redis.
// This method blocks until the context is cancelled.
func (p *RedisPublisher) Start(ctx context.Context) error {
	p.debug("starting Redis publisher")
	p.debug("redis: %s", p.redisURL)
	p.debug("nodeId: %s", p.nodeID)
	p.debug("pub/sub channel: %s", p.pubSubChannel)
	p.debug("stream: %s", p.streamName)
	p.debug("interval: %s", p.interval)

	// Verify connection
	p.debug("pinging Redis...")
	if err := p.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("failed to connect to Redis: %w", err)
	}
	p.debug("Redis ping successful")

	// Send initial status immediately
	p.debug("sending initial heartbeat...")
	if err := p.publishStatus(ctx); err != nil {
		p.log("warning", "   - Warning: Initial Redis status publish failed: %v", err)
	}

	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			p.debug("context cancelled, stopping publisher")
			return ctx.Err()
		case <-ticker.C:
			if err := p.publishStatus(ctx); err != nil {
				p.log("warning", "   - Warning: Redis status publish failed: %v", err)
			}
			// Trigger network keep-alive every 60s (every 2nd heartbeat at 30s interval)
			p.heartbeatCount++
			if p.heartbeatCount%2 == 0 {
				if err := network.KeepAlive(ctx); err != nil {
					p.debug("network keep-alive failed: %v", err)
				}
			}
		}
	}
}

// publishStatus collects status and publishes to both Pub/Sub and Streams.
func (p *RedisPublisher) publishStatus(ctx context.Context) error {
	// Collect current status
	nodeStatus, err := p.collector.CollectCompact()
	if err != nil {
		return fmt.Errorf("failed to collect status: %w", err)
	}

	// Feed the collected status to every registered observer (auto-stop,
	// inference-queue reconciliation, ...) before publishing, reusing this
	// collection rather than each observer triggering its own stats/nvidia-smi
	// sweep. Held under RLock only for the duration of the iteration -- every
	// registered callback returns fast (the reconcilers that do real work,
	// e.g. #612's docker-ps probe, dispatch it via `go` rather than running it
	// here), so this never blocks a concurrent SetOnStatus for long.
	p.mu.RLock()
	for _, fn := range p.onStatusFns {
		fn(nodeStatus)
	}
	p.mu.RUnlock()

	// Get device code (thread-safe)
	deviceCode := p.getDeviceCode()

	// Build status message
	msg := StatusMessage{
		Version:         "1.0",
		Timestamp:       time.Now().UTC().Format(time.RFC3339),
		NodeID:          p.nodeID,
		HeadscaleNodeID: p.headscaleNodeID,
		StableNodeID:    p.stableNodeID,
		Machine:         p.machine,
		DeviceCode:      deviceCode,
		Status:          nodeStatus,
		Permissions:     p.currentPermissions(),
		AgentVersion:    p.agentVersion,
	}
	if p.statsFn != nil {
		msg.Stats = p.statsFn()
	}
	if p.autoUpdateFn != nil {
		msg.AutoUpdate = p.autoUpdateFn()
	}
	if p.declaredSessionsFn != nil {
		msg.DeclaredSessions = p.declaredSessionsFn()
	}

	return p.publishMessage(ctx, msg, deviceCode)
}

// publishMessage writes one heartbeat to both destinations. Split out of
// publishStatus so the write half is testable without a live status collector.
func (p *RedisPublisher) publishMessage(ctx context.Context, msg StatusMessage, deviceCode string) error {
	// Marshal to JSON
	jsonData, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("failed to marshal status: %w", err)
	}

	p.debug("heartbeat: nodeId=%s, headscaleNodeId=%s, deviceCode=%s, timestamp=%s", msg.NodeID, msg.HeadscaleNodeID, msg.DeviceCode, msg.Timestamp)
	p.debug("heartbeat: payload (%d bytes): %s", len(jsonData), string(jsonData))

	// Durable stream FIRST, and it owns the error. See the APIPublisher's
	// publishMessage for the full rationale (citadel-cli#722): the stream is
	// what the platform's NodeStatusWorker consumes to update the node's
	// last-reported timestamp, while the pub/sub publish only drives live UI
	// freshness. Making the best-effort write a gate on the reliable one is
	// what dropped a healthy node out of the fabric.
	//
	// Unlike the API publisher, both writes here share ONE Redis connection, so
	// their failures are strongly correlated and this ordering is a correctness
	// and consistency fix rather than a fix for an observed failure mode.
	streamFields := map[string]any{
		"nodeId":    p.nodeID,
		"timestamp": msg.Timestamp,
		"payload":   string(jsonData),
	}
	if deviceCode != "" {
		streamFields["deviceCode"] = deviceCode
	}

	streamErr := p.client.XAdd(ctx, &redis.XAddArgs{
		Stream: p.streamName,
		Values: streamFields,
		MaxLen: 10000, // Keep last 10k messages to prevent unbounded growth
		Approx: true,  // Approximate trimming for performance
	}).Err()
	if streamErr == nil {
		p.debug("heartbeat: stream XADD successful")
	}
	// Cross-process freshness marker for `citadel status` (#726): this
	// process (a long-running `citadel work`) is the only writer, and status
	// is a separate short-lived invocation with no other handle on it.
	// Best-effort -- never lets a marker-write failure turn a successful
	// heartbeat into a reported failure. Skipped entirely when markerDir is
	// unset (every test in this package; production sets it via
	// RedisPublisherConfig.MarkerDir).
	if p.markerDir != "" {
		now := time.Now()
		if streamErr == nil {
			_ = RecordSuccess(p.markerDir, now)
		} else {
			_ = RecordFailure(p.markerDir, now, streamErr)
		}
		p.emitRefusalAlert(now)
	}

	// Best-effort Pub/Sub for real-time UI updates. Never fatal.
	p.debug("heartbeat: publishing to channel %s", p.pubSubChannel)
	if pubErr := p.client.Publish(ctx, p.pubSubChannel, jsonData).Err(); pubErr != nil {
		p.debug("heartbeat: pub/sub publish failed (non-fatal): %v", pubErr)
		if report, escalate := p.pubSubHealth.recordFailure(time.Now()); escalate {
			p.log("warning", "   - Warning: heartbeat pub/sub publish to %s failing (%s): %v (live UI updates only; durable status stream unaffected)",
				p.pubSubChannel, report.describe(), pubErr)
		}
	} else {
		p.debug("heartbeat: pub/sub publish successful")
		if report, recovered := p.pubSubHealth.recordSuccess(time.Now()); recovered {
			p.log("info", "   - heartbeat pub/sub publish to %s recovered after %s",
				p.pubSubChannel, report.describe())
		}
	}

	if streamErr != nil {
		return fmt.Errorf("failed to add to durable stream %s: %w", p.streamName, streamErr)
	}
	return nil
}

// SetDeviceCode updates the device code (used after device auth completes).
// This method is thread-safe.
func (p *RedisPublisher) SetDeviceCode(code string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deviceCode = code
}

// getDeviceCode returns the device code in a thread-safe manner.
func (p *RedisPublisher) getDeviceCode() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.deviceCode
}

// emitRefusalAlert raises the node-side alert once when a persistent 401/403
// refusal is first detected (and again if the status changes). See the API
// publisher's identical helper for the rationale.
func (p *RedisPublisher) emitRefusalAlert(now time.Time) {
	refusal, ok := DetectBackendRefusal(LoadMarker(p.markerDir), now)
	if !ok {
		p.lastRefusalStatus = 0
		return
	}
	if p.lastRefusalStatus == refusal.StatusCode {
		return
	}
	p.lastRefusalStatus = refusal.StatusCode
	p.log("warning", "   - %s", refusal.AlertMessage())
}

// PublishOnce sends a single status update and returns.
// Useful for testing or one-time status updates.
func (p *RedisPublisher) PublishOnce(ctx context.Context) error {
	return p.publishStatus(ctx)
}

// Close closes the Redis connection.
func (p *RedisPublisher) Close() error {
	if p.client != nil {
		return p.client.Close()
	}
	return nil
}

// NodeID returns the configured node ID.
func (p *RedisPublisher) NodeID() string {
	return p.nodeID
}

// Interval returns the configured publish interval.
func (p *RedisPublisher) Interval() time.Duration {
	return p.interval
}

// PubSubChannel returns the Pub/Sub channel name.
func (p *RedisPublisher) PubSubChannel() string {
	return p.pubSubChannel
}

// StreamName returns the Stream name.
func (p *RedisPublisher) StreamName() string {
	return p.streamName
}

// SetPermissions updates the permission state included in heartbeats as a
// one-time snapshot. Prefer SetPermissionsProvider: a snapshot never reflects
// a permission (or the node passcode) changed after this call, e.g. by
// `citadel passcode set`/`clear` run in a separate process, or a Control
// Center edit, while this worker keeps running (citadel #758).
func (p *RedisPublisher) SetPermissions(perms *PermissionState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.permissions = perms
}

// SetPermissionsProvider registers a function re-read on every publish
// instead of a static snapshot, so heartbeats reflect the CURRENT permissions
// state (including HasPasscode) rather than whatever was set at worker
// startup. Mirrors SetStatsProvider's cache-read contract: fn must be cheap
// and non-blocking (config.LoadPermissions is a small YAML file read) and may
// return nil.
func (p *RedisPublisher) SetPermissionsProvider(fn func() *PermissionState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.permissionsFn = fn
}

// currentPermissions resolves the permissions to attach to this heartbeat:
// the live provider if one is registered, else the static snapshot.
func (p *RedisPublisher) currentPermissions() *PermissionState {
	p.mu.RLock()
	fn := p.permissionsFn
	static := p.permissions
	p.mu.RUnlock()
	if fn != nil {
		return fn()
	}
	return static
}
