package status

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// AutoStopEnvVar gates the optional auto-stop-when-idle behavior. It is OFF
// unless explicitly set to a truthy value ("1", "true", "yes", "on"). This is
// the safety switch required by citadel #416: a node NEVER auto-evicts a
// managed service unless the operator has opted in.
const AutoStopEnvVar = "SERVICE_AUTO_STOP_WHEN_IDLE"

// AutoStopThresholdEnvVar overrides how many seconds a service must be
// confirmed idle before auto-stop acts. When unset/invalid it falls back to the
// shared idle threshold (SERVICE_IDLE_THRESHOLD_SECONDS / DefaultIdleThresholdSeconds),
// so "enabled but threshold unset" still uses a positive default (never 0).
const AutoStopThresholdEnvVar = "SERVICE_AUTO_STOP_IDLE_SECONDS"

// AutoStopEnabled reports whether the operator has opted into auto-stop. Default
// is false: any value other than a recognized truthy token leaves it off.
func AutoStopEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(AutoStopEnvVar))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// AutoStopThresholdSeconds returns the configured auto-stop idle threshold in
// seconds. It reads AutoStopThresholdEnvVar and falls back to the shared idle
// threshold when unset, empty, non-numeric, or non-positive.
func AutoStopThresholdSeconds() int {
	if v := os.Getenv(AutoStopThresholdEnvVar); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			return n
		}
	}
	return IdleThresholdSeconds()
}

// EntityKind distinguishes the two managed-service lifecycles auto-stop must
// drive: manifest/embedded services (stopped via a compose "down") and catalog
// apps (stopped via docker stop). The two have different stop paths, so the
// reconciler reports which kind an idle candidate is and the caller routes the
// stop accordingly.
type EntityKind string

const (
	// EntityService is a manifest-declared or embedded managed service.
	EntityService EntityKind = "service"
	// EntityApp is an installed catalog app (e.g. a vLLM catalog app). This is
	// the entity kind behind the #421 idle-diffusers incident, so it must be
	// covered, not silently skipped.
	EntityApp EntityKind = "app"
)

// IdleCandidate names a single running managed entity that is confirmed idle
// past the auto-stop threshold. Kind selects the stop path; Name is the logical
// service/app name that stop path expects.
type IdleCandidate struct {
	Kind EntityKind
	Name string
}

// StopFunc stops one idle candidate. It is injected so the reconciler carries
// no dependency on the jobs/apps packages (avoiding an import cycle: internal/status
// is imported by them) and stays unit-testable without Docker. It returns an
// error describing why a stop failed; the reconciler logs it and moves on.
type StopFunc func(c IdleCandidate) error

// LogFunc is an optional structured logger for auto-stop actions. level is one
// of "info"/"warning". A nil logger discards output.
type LogFunc func(level, format string, args ...any)

// AutoStopReconciler evicts confirmed-idle managed services when the operator
// has opted in. It is deliberately conservative: it acts ONLY on a service that
// reports a concrete idle signal (IdleState present, Idle==true) whose
// IdleSeconds meets or exceeds the configured threshold. A service with an
// ABSENT idle signal (the collector omits it when it cannot scrape/derive one)
// is never touched -- "we don't know" is never treated as "idle".
//
// It holds no telemetry state of its own: it consumes a NodeStatus that the
// heartbeat path already collected, so enabling auto-stop adds no extra
// docker/nvidia-smi execs on the (often overloaded) node.
type AutoStopReconciler struct {
	enabled          bool
	thresholdSeconds int64
	stop             StopFunc
	log              LogFunc
	// idleUnload holds per-service idle_unload_after thresholds in seconds
	// (citadel-cli#2884). A service listed here is unloaded after its own
	// window even when the node-wide env gate is off.
	idleUnload map[string]int64
}

// MinIdleUnloadAfter is the shortest accepted idle_unload_after. A shorter
// window would unload an engine between the turns of one conversation.
const MinIdleUnloadAfter = time.Minute

// ParseIdleUnloadAfter parses a service's idle_unload_after value (a Go
// duration such as "15m"). Empty or "0" means off and returns 0 with no
// error. A negative, malformed or sub-minute value is refused.
func ParseIdleUnloadAfter(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" || v == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("idle_unload_after %q: %w", v, err)
	}
	if d == 0 {
		return 0, nil
	}
	if d < MinIdleUnloadAfter {
		return 0, fmt.Errorf("idle_unload_after %q: must be 0 (off) or at least %s", v, MinIdleUnloadAfter)
	}
	return d, nil
}

// IdleUnloadThresholds turns per-service idle_unload_after values into the
// thresholds the reconciler acts on. A pinned service never gets one: pinned
// means never unloaded. Off values are dropped, and a refused value is
// reported and left off, so a typo never unloads anything.
func IdleUnloadThresholds(values map[string]string, pinned []string) (map[string]int64, []error) {
	pin := make(map[string]bool, len(pinned))
	for _, p := range pinned {
		pin[p] = true
	}
	out := map[string]int64{}
	var errs []error
	for name, v := range values {
		d, err := ParseIdleUnloadAfter(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("service %q: %w", name, err))
			continue
		}
		if d == 0 || pin[name] {
			continue
		}
		out[name] = int64(d / time.Second)
	}
	return out, errs
}

// WithIdleUnload sets the per-service idle_unload_after thresholds in
// seconds. Non-positive entries are ignored. Returns r for chaining.
func (r *AutoStopReconciler) WithIdleUnload(thresholds map[string]int64) *AutoStopReconciler {
	if r == nil {
		return nil
	}
	var m map[string]int64
	for name, secs := range thresholds {
		if secs <= 0 {
			continue
		}
		if m == nil {
			m = map[string]int64{}
		}
		m[name] = secs
	}
	r.idleUnload = m
	return r
}

// NewAutoStopReconciler builds a reconciler. enabled/thresholdSeconds are
// typically sourced from AutoStopEnabled()/AutoStopThresholdSeconds(). A
// non-positive threshold is clamped to the shared idle default so an eviction
// can never fire on a zero threshold. stop is required; log may be nil.
func NewAutoStopReconciler(enabled bool, thresholdSeconds int, stop StopFunc, log LogFunc) *AutoStopReconciler {
	if thresholdSeconds <= 0 {
		thresholdSeconds = IdleThresholdSeconds()
	}
	return &AutoStopReconciler{
		enabled:          enabled,
		thresholdSeconds: int64(thresholdSeconds),
		stop:             stop,
		log:              log,
	}
}

// Enabled reports whether the reconciler will act.
func (r *AutoStopReconciler) Enabled() bool {
	return r != nil && r.stop != nil && (r.enabled || len(r.idleUnload) > 0)
}

// Candidates returns the confirmed-idle eviction candidates in a status,
// without stopping anything. Exposed for the operator surface (so "citadel
// services" can show what WOULD be stopped) and for tests. Only running
// entities with a present idle signal past the threshold qualify. A pinned
// service never qualifies (citadel-cli#2884). A service with its own
// idle_unload_after uses that window; every other entity uses the node-wide
// threshold, and only while the node-wide gate is on.
func (r *AutoStopReconciler) Candidates(st *NodeStatus) []IdleCandidate {
	if st == nil {
		return nil
	}
	var out []IdleCandidate
	for i := range st.Services {
		s := &st.Services[i]
		if s.Status != ServiceStatusRunning || s.Pinned {
			continue
		}
		if threshold, ok := r.serviceThreshold(s.Name); ok && qualifies(s.IdleState, threshold) {
			out = append(out, IdleCandidate{Kind: EntityService, Name: s.Name})
		}
	}
	if !r.enabled {
		return out
	}
	for i := range st.Apps {
		a := &st.Apps[i]
		if a.Status == ServiceStatusRunning && qualifies(a.IdleState, r.thresholdSeconds) {
			out = append(out, IdleCandidate{Kind: EntityApp, Name: a.Name})
		}
	}
	return out
}

// serviceThreshold returns the idle window for a managed service: its own
// idle_unload_after when set, else the node-wide threshold while the
// node-wide gate is on. ok is false when nothing applies to it.
func (r *AutoStopReconciler) serviceThreshold(name string) (int64, bool) {
	if secs, ok := r.idleUnload[name]; ok {
		return secs, true
	}
	return r.thresholdSeconds, r.enabled
}

// qualifies reports whether an idle signal is a confirmed idle-past-threshold
// state. A nil signal (unknown) never qualifies: this is the core safety
// guard.
func qualifies(idle *IdleState, thresholdSeconds int64) bool {
	if idle == nil || !idle.Idle {
		return false
	}
	return idle.IdleSeconds >= thresholdSeconds
}

// Reconcile evicts every confirmed-idle candidate in the status when auto-stop
// is enabled, logging each action. It is a no-op (returns 0) when disabled, so
// the default-OFF contract holds even if it is wired unconditionally. Returns
// the number of stop calls that succeeded.
func (r *AutoStopReconciler) Reconcile(st *NodeStatus) int {
	if !r.Enabled() {
		return 0
	}
	stopped := 0
	for _, c := range r.Candidates(st) {
		threshold := r.thresholdSeconds
		if c.Kind == EntityService {
			threshold, _ = r.serviceThreshold(c.Name)
		}
		r.logf("info", "   - auto-stop: %s %q idle past %ds threshold, stopping to reclaim resources",
			c.Kind, c.Name, threshold)
		if err := r.stop(c); err != nil {
			r.logf("warning", "   - auto-stop: failed to stop %s %q: %v", c.Kind, c.Name, err)
			continue
		}
		r.logf("info", "   - auto-stop: stopped %s %q", c.Kind, c.Name)
		stopped++
	}
	return stopped
}

func (r *AutoStopReconciler) logf(level, format string, args ...any) {
	if r.log != nil {
		r.log(level, format, args...)
	}
}

// idleAge is a tiny helper for callers/tests that want the idle age as a
// Duration from an IdleState (which stores seconds on the wire).
func idleAge(idle *IdleState) time.Duration {
	if idle == nil {
		return 0
	}
	return time.Duration(idle.IdleSeconds) * time.Second
}
