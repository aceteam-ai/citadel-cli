package heartbeat

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/redisapi"
	"gopkg.in/yaml.v3"
)

// markerFile is the on-disk basename of the cross-process heartbeat freshness
// marker. This package takes a configDir parameter rather than resolving one
// itself (same standalone convention as config.LoadEnergy/SaveEnergy), but
// unlike those, the caller must NOT pass platform.ConfigDir() here: that path
// is invoker-scoped (user-local unless root) and will silently diverge
// between the systemd-root `citadel work` that writes this marker and an
// interactive non-root `citadel status` that reads it -- exactly the
// duplicate-state-dir failure mode citadel-cli#383 fixed for tsnet state.
// Callers pass network.GetNodeConfigDir(), the same machine-convergent
// directory worklock's lock file already uses for this reason.
const markerFile = "heartbeat_marker.yaml"

// DefaultStaleAfter is the age past which a last-successful-heartbeat is
// treated as stale rather than merely "old". It is a fixed heuristic -- not
// tied to the live worker's configured --heartbeat interval, which a
// separate short-lived `citadel status` invocation has no way to read off a
// long-running `citadel work` process -- set to roughly 3x the default 30s
// interval so one or two missed cycles do not immediately cry wolf.
const DefaultStaleAfter = 3 * time.Minute

// Marker is the last-known state of the DURABLE heartbeat write (the
// XADD/StreamAdd call in redis.go/api.go's publishMessage), persisted so a
// separate `citadel status` invocation can report freshness for a heartbeat
// published by a long-running `citadel work` process (citadel-cli#726).
//
// This tracks the durable stream write only, not the best-effort pub/sub
// publish -- pub/sub freshness is already surfaced live by
// cmd/status.go:printPubSubInfo (#723), which reads the running worker's
// in-memory pubSubHealth over loopback. The two are deliberately distinct
// signals: "durable stream stale" (this marker) means the node is at risk of
// falling out of the fabric; "pub/sub failing, stream landing" (printPubSubInfo)
// means only live-dashboard freshness is degraded.
type Marker struct {
	// LastSuccessAt is when the durable stream write last succeeded. Zero
	// means never -- either this is a fresh install/config dir, or every
	// attempt so far has failed.
	LastSuccessAt time.Time `yaml:"last_success_at"`
	// LastAttemptAt is when the durable stream write was last attempted
	// (success or failure). Comparing it against LastSuccessAt distinguishes
	// "the worker stopped publishing entirely" (both stale) from "the worker
	// is publishing but every write fails" (LastAttemptAt fresh,
	// LastSuccessAt stale).
	LastAttemptAt time.Time `yaml:"last_attempt_at"`
	// ConsecutiveFailures counts durable-write failures since the last
	// success. Reset to 0 on success.
	ConsecutiveFailures int `yaml:"consecutive_failures,omitempty"`
	// LastError is the most recent durable-write failure's error string, if
	// any. Cleared on success.
	LastError string `yaml:"last_error,omitempty"`
	// FailureSince is when the current run of consecutive failures began.
	// Zero when no failure is current (or when reading a marker written by a
	// build that predates this field). It lets status distinguish a refusal
	// that has persisted for hours from a one-off blip without relying on a
	// LastSuccessAt that may never have existed.
	FailureSince time.Time `yaml:"failure_since,omitempty"`
	// LastAuthorizationStatus is the HTTP 401/403 from the most recent durable
	// write refusal, else zero. Typed state from redisapi.AuthorizationError
	// (never a string parse) so the long-running-refusal alert is reliable.
	LastAuthorizationStatus int `yaml:"last_authorization_status,omitempty"`
}

// LoadMarker reads the heartbeat marker from configDir. A missing or
// unreadable file returns a zero-value Marker (never an error): the marker
// is a best-effort freshness signal, and a node that has never written one
// (fresh install, config dir predates this feature, or `citadel status` run
// with a different config dir than the live worker) must read as "unknown",
// not as an error.
func LoadMarker(configDir string) *Marker {
	m := &Marker{}
	data, err := os.ReadFile(filepath.Join(configDir, markerFile))
	if err != nil {
		return m
	}
	_ = yaml.Unmarshal(data, m)
	return m
}

// saveMarker writes m to configDir, creating the directory if needed.
func saveMarker(configDir string, m *Marker) error {
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		return fmt.Errorf("marshal heartbeat marker: %w", err)
	}
	return os.WriteFile(filepath.Join(configDir, markerFile), data, 0644)
}

// RecordSuccess updates the on-disk marker after a successful durable
// heartbeat write. Best-effort: publishMessage's return value is driven
// solely by the Redis/API write it already performed, so a failure here must
// never turn a successful heartbeat into a reported failure (reporting is
// not the apply path -- see #733's nodestate note for the same principle
// applied to the control-plane side). Callers therefore ignore the error.
func RecordSuccess(configDir string, at time.Time) error {
	m := LoadMarker(configDir)
	m.LastSuccessAt = at
	m.LastAttemptAt = at
	m.ConsecutiveFailures = 0
	m.LastError = ""
	m.FailureSince = time.Time{}
	m.LastAuthorizationStatus = 0
	return saveMarker(configDir, m)
}

// RecordFailure updates the on-disk marker after a failed durable heartbeat
// write. Best-effort for the same reason as RecordSuccess.
func RecordFailure(configDir string, at time.Time, writeErr error) error {
	m := LoadMarker(configDir)
	// A failure run is only "current" while the worker keeps attempting. A
	// gap longer than DefaultStaleAfter since the previous attempt (worker
	// stopped, machine asleep) ends the old run, so a restart after idle
	// starts a new run instead of inheriting the downtime as refusal time.
	gap := !m.LastAttemptAt.IsZero() && at.Sub(m.LastAttemptAt) > DefaultStaleAfter
	if m.ConsecutiveFailures == 0 || m.FailureSince.IsZero() || gap {
		m.FailureSince = at
	}
	m.LastAttemptAt = at
	m.ConsecutiveFailures++
	if writeErr != nil {
		m.LastError = writeErr.Error()
	}
	if denied, ok := redisapi.AsAuthorizationError(writeErr); ok {
		m.LastAuthorizationStatus = denied.StatusCode
	} else {
		m.LastAuthorizationStatus = 0
	}
	return saveMarker(configDir, m)
}

// FreshnessState classifies a Marker for display.
type FreshnessState int

const (
	// FreshnessUnknown means no successful durable write has ever been
	// recorded in this config dir. Deliberately NOT treated as healthy: an
	// absent signal (worker never started, worker predates this feature, or
	// a wedged worker that never got past its first publish) must not read
	// as "fine" just because there is nothing to warn about.
	FreshnessUnknown FreshnessState = iota
	// FreshnessOK means the last successful durable write is within
	// staleAfter.
	FreshnessOK
	// FreshnessStale means the last successful durable write is older than
	// staleAfter -- the strong "heartbeat is not landing" signal #726 asks
	// for.
	FreshnessStale
)

// Freshness classifies m as of now, using staleAfter as the staleness
// threshold (pass DefaultStaleAfter unless a caller has a better bound). It
// returns the age of the last success alongside the state; age is only
// meaningful when the state is not FreshnessUnknown.
func Freshness(m *Marker, now time.Time, staleAfter time.Duration) (FreshnessState, time.Duration) {
	if m == nil || m.LastSuccessAt.IsZero() {
		return FreshnessUnknown, 0
	}
	age := now.Sub(m.LastSuccessAt)
	if age > staleAfter {
		return FreshnessStale, age
	}
	return FreshnessOK, age
}

// attemptFreshWindow bounds how recently a durable-write ATTEMPT (success or
// failure) must have happened for this node to conclude the worker is still
// actively trying to reach the backend. It is deliberately much shorter than
// DefaultStaleAfter: the publish interval is ~30s, so an attempt within 90s
// (3x that) means the worker loop is alive right now, regardless of whether
// its writes are succeeding. Used to distinguish BackendDown ("the worker is
// alive and trying, but every attempt fails or the last success is stale")
// from BackendUnknown ("nothing has attempted a write recently -- most
// likely the worker itself isn't running, which citadel status's "Status:
// not running" line already covers; this package must not blame the
// backend for that").
const attemptFreshWindow = 90 * time.Second

// BackendState classifies node<->backend heartbeat connectivity for display
// (citadel-cli#429 Part 1). It is a strictly finer-grained read of the same
// Marker Freshness already classifies: BackendHealth additionally considers
// ConsecutiveFailures (to distinguish "landing cleanly" from "landing but
// flaky") and LastAttemptAt (to distinguish "the backend is unreachable" from
// "this node has nothing to say" -- see attemptFreshWindow above).
type BackendState int

const (
	// BackendUnknown: no evidence either way. Either no marker has ever been
	// written (fresh install, config dir the live worker does not share), or
	// the last known success AND the last known attempt are both stale --
	// most likely because the worker that would write them is not running at
	// all, a condition the "Status: not running" line already reports.
	// Deliberately never rendered as healthy.
	BackendUnknown BackendState = iota
	// BackendReachable: the last durable write succeeded within
	// DefaultStaleAfter, and at most one attempt has failed since (isolated
	// blips do not warrant a warning).
	BackendReachable
	// BackendDegraded: the last durable write succeeded within
	// DefaultStaleAfter, but two or more consecutive attempts have since
	// failed -- landing, but flaky enough that an operator should know before
	// it becomes BackendDown.
	BackendDegraded
	// BackendDown: the last successful write is stale (or none ever
	// succeeded), but the worker IS actively attempting writes (an attempt
	// within attemptFreshWindow) -- i.e. the worker is alive and reachable
	// enough to try, but the backend itself is not landing writes. This is
	// the strong "heartbeat is not reaching the platform" signal.
	BackendDown
)

// String renders a BackendState as the lowercase token used both in
// `citadel status`'s human-readable line and its `--json`/dashboard
// machine-readable output, so the two never drift apart.
func (s BackendState) String() string {
	switch s {
	case BackendReachable:
		return "reachable"
	case BackendDegraded:
		return "degraded"
	case BackendDown:
		return "down"
	default:
		return "unknown"
	}
}

// BackendHealth classifies m as of now using the fixed thresholds
// DefaultStaleAfter (success freshness) and attemptFreshWindow (attempt
// freshness) -- see their doc comments for why these are fixed rather than
// caller-supplied. It returns the age of the last successful durable write
// alongside the state; age is zero when no success has ever been recorded
// (BackendUnknown or a not-yet-succeeded BackendDown), and is otherwise
// always populated -- including for BackendDown and BackendDegraded --
// because callers render "last ok Xs ago" for every state that has one, not
// just BackendReachable.
//
// This measures the reachability of whatever the running heartbeat
// publisher's durable write actually targets: `redis.aceteam.ai` directly in
// direct-Redis mode, or the AceTeam HTTPS API in API mode (the normal
// post-`citadel init` configuration, where the two are the same backend).
// v1 does not distinguish the two paths -- see the caller-side doc comment
// for the full caveat.
func BackendHealth(m *Marker, now time.Time) (BackendState, time.Duration) {
	if m == nil {
		return BackendUnknown, 0
	}

	attemptFresh := !m.LastAttemptAt.IsZero() && now.Sub(m.LastAttemptAt) <= attemptFreshWindow

	if m.LastSuccessAt.IsZero() {
		// Never succeeded. Only distinguishable from "worker not running" by
		// a fresh attempt: the worker is trying and failing every time.
		if attemptFresh {
			return BackendDown, 0
		}
		return BackendUnknown, 0
	}

	age := now.Sub(m.LastSuccessAt)
	if age <= DefaultStaleAfter {
		if m.ConsecutiveFailures >= 2 {
			return BackendDegraded, age
		}
		return BackendReachable, age
	}

	// Last success is stale. Still down (not unknown) as long as the worker
	// is visibly still trying.
	if attemptFresh {
		return BackendDown, age
	}
	return BackendUnknown, age
}

// BackendRefusalAfter is how long a node's durable heartbeats must have been
// refused by an HTTP 401/403 before `citadel status` promotes it to the
// headline warning and the running worker raises a node-side alert. One hour
// is comfortably past every transient auth/permission blip observed so far,
// while surfacing a weeks-long refusal long before an operator happens to run
// status. A single 401/403 response is still never treated as proof of a
// cause (see redisapi.AuthorizationError); persistence is the new evidence.
const BackendRefusalAfter = time.Hour

// BackendRefusal describes a persistent HTTP 401/403 refusal of this node's
// durable heartbeat writes. StatusCode is the refusal status, Age is how long
// the current run of consecutive failures has lasted (from FailureSince; for a
// marker written by a build that predates FailureSince, the time since the
// last success), and
// ConsecutiveFailures is the marker's failure count at detection time.
type BackendRefusal struct {
	StatusCode          int
	Age                 time.Duration
	ConsecutiveFailures int
}

// Headline is the one-line, operator-facing summary.
func (r BackendRefusal) Headline() string {
	return fmt.Sprintf("BACKEND REFUSING HEARTBEATS (HTTP %d, no successful report for %s)",
		r.StatusCode, r.Age.Round(time.Second))
}

// Causes names the likely server-side states an operator should check. It
// deliberately says "likely" and lists alternatives: a long-running 403 is
// strong evidence that something needs attention, but no response body or
// status code can distinguish these causes by itself.
func (r BackendRefusal) Causes() string {
	return "Likely causes: revoked or unverified device credential, membership removed, or this node archived server-side."
}

// Remedy is the single command that starts a fresh enrollment.
func (r BackendRefusal) Remedy() string {
	return "Fix: re-enroll this node with 'citadel logout && citadel init'."
}

// AlertMessage is the node-side log alert emitted once when a persistent
// refusal is first observed (and again if the refusal status changes).
func (r BackendRefusal) AlertMessage() string {
	return fmt.Sprintf("ALERT: %s. %s %s", r.Headline(), r.Causes(), r.Remedy())
}

// refusalStatusCode returns the typed authorization status, falling back to a
// bounded parse of LastError for markers written by older builds (which only
// recorded the error string). The fallback only recognizes the exact "HTTP
// NNN" token the redisapi error formats; it never infers a cause from bodies.
func refusalStatusCode(m *Marker) int {
	if m == nil {
		return 0
	}
	if m.LastAuthorizationStatus == 401 || m.LastAuthorizationStatus == 403 {
		return m.LastAuthorizationStatus
	}
	for _, code := range []int{401, 403} {
		if strings.Contains(m.LastError, fmt.Sprintf("HTTP %d", code)) {
			return code
		}
	}
	return 0
}

// DetectBackendRefusal reports a long-running authorization refusal of the
// durable heartbeat write. It requires a typed 401/403, at least two
// consecutive failures, a current failure run at least BackendRefusalAfter
// long, and a BackendDown classification (the worker is still trying, so the
// refusal is current rather than "the worker stopped long ago").
//
// The run length is measured from FailureSince, never from LastSuccessAt when
// FailureSince is known: time since the last success includes any downtime
// (worker stopped, machine asleep), so a restart after a long idle followed by
// two quick 401/403s would otherwise read as an hours-long refusal and tell
// the operator to discard the enrollment. LastSuccessAt is only a fallback for
// markers written by older builds that lack FailureSince.
func DetectBackendRefusal(m *Marker, now time.Time) (BackendRefusal, bool) {
	statusCode := refusalStatusCode(m)
	if statusCode == 0 || m.ConsecutiveFailures < 2 {
		return BackendRefusal{}, false
	}
	state, _ := BackendHealth(m, now)
	if state != BackendDown {
		return BackendRefusal{}, false
	}
	age := time.Duration(0)
	switch {
	case !m.FailureSince.IsZero():
		age = now.Sub(m.FailureSince)
	case !m.LastSuccessAt.IsZero():
		age = now.Sub(m.LastSuccessAt)
	case !m.LastAttemptAt.IsZero():
		age = now.Sub(m.LastAttemptAt)
	}
	if age < BackendRefusalAfter {
		return BackendRefusal{}, false
	}
	return BackendRefusal{
		StatusCode:          statusCode,
		Age:                 age,
		ConsecutiveFailures: m.ConsecutiveFailures,
	}, true
}
