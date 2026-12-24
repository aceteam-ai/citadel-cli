package declaredsession

import (
	"context"
	"errors"
	"sync"
)

// HostLifecycle is the part of Manager the host reconciler drives. Manager
// already refuses every unsafe change (revision checks under the operation
// lock, exact scope and birth proofs, stop marker vetoes), so the reconciler
// only decides WHICH call to make, never how to make it safely.
type HostLifecycle interface {
	Inventory(context.Context) ([]ManagedStatus, error)
	Start(context.Context, string) (ManagedStatus, error)
	Stop(context.Context, string) (ManagedStatus, error)
}

// HostAction is what one reconcile pass did for one declaration.
type HostAction string

const (
	HostActionNone  HostAction = "none"
	HostActionStart HostAction = "start"
	HostActionStop  HostAction = "stop"
)

// HostOutcome is one declaration's result. Classification is the manager's
// observation after the action (or before it when nothing was done).
type HostOutcome struct {
	Name           string
	Action         HostAction
	Classification string
	Err            error
}

// HostPass is one level-triggered pass. ConfigError is set when sessions.yaml
// could not be loaded; Outcomes then holds the last-known-good result and no
// action was taken.
type HostPass struct {
	ConfigError error
	Outcomes    []HostOutcome
}

// liveHolderPhases are phases an authenticated holder reports while it owns
// its scope. A disabled declaration in one of these is stopped.
var liveHolderPhases = map[string]bool{
	"running": true, "restart_wait": true, "restarting": true, "config_drift": true,
	"holder_outdated": true, "crashloop": true, "event_queue_overflow": true, "name_conflict": true,
}

// DecideHost is the pure host-mode rule for one observed declaration:
//
//   - an observation error (holder_lost, starting, isolation_unavailable, an
//     unreadable record) is reported and never acted on: a dead holder with a
//     live child must not be double-spawned;
//   - an enabled declaration that never started is started;
//   - an enabled declaration whose holder stopped without a stop marker is
//     started again, because for "always" and "on-failure" that state only
//     arises when the holder itself was signalled (worker host shutdown, user
//     manager restart, reboot). Under "never" the same state also follows a
//     child exit, so it is restarted only when the holder ran in an earlier
//     boot;
//   - stopped_clean, config_conflict and any stop marker stay down: only an
//     explicit operator start clears them;
//   - running, config_drift and holder_outdated holders are left alone (no
//     surprise restarts);
//   - a disabled declaration with an authenticated live holder is stopped.
func DecideHost(d Declaration, status ManagedStatus, observeErr error, currentBoot string) HostAction {
	if observeErr != nil || d.IsContainer() {
		return HostActionNone
	}
	if !d.Enabled {
		if validProcessIdentity(status.State.Holder) && liveHolderPhases[status.Classification] {
			return HostActionStop
		}
		return HostActionNone
	}
	if status.StopMarker {
		return HostActionNone
	}
	switch status.Classification {
	case "not_started":
		return HostActionStart
	case "stopped":
		if status.State.Phase != "stopped" {
			return HostActionNone
		}
		if d.Restart.Policy != "never" {
			return HostActionStart
		}
		holderBoot := status.State.Holder.BootID
		if currentBoot != "" && holderBoot != "" && holderBoot != currentBoot {
			return HostActionStart
		}
	}
	return HostActionNone
}

// HostReconciler runs level-triggered passes over the node's host-mode
// declarations and remembers the last pass that loaded a valid configuration.
// One pass runs at a time; callers may trigger passes from any goroutine.
type HostReconciler struct {
	Load        func() (Snapshot, error)
	Manager     HostLifecycle
	CurrentBoot func() string

	mu       sync.Mutex
	lastGood []HostOutcome
	last     HostPass
}

// Last returns the most recent pass (a copy).
func (r *HostReconciler) Last() HostPass {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.last
	out.Outcomes = append([]HostOutcome(nil), r.last.Outcomes...)
	return out
}

// Pass loads the desired set, inventories every host declaration, then acts.
// Nothing is started or stopped when the configuration cannot be loaded or
// the inventory cannot be taken for that declaration.
func (r *HostReconciler) Pass(ctx context.Context) HostPass {
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshot, err := r.Load()
	if err != nil {
		r.last = HostPass{ConfigError: err, Outcomes: append([]HostOutcome(nil), r.lastGood...)}
		return r.last
	}
	statuses, inventoryErr := r.Manager.Inventory(ctx)
	byName := make(map[string]ManagedStatus, len(statuses))
	for _, status := range statuses {
		byName[status.Name] = status
	}
	boot := ""
	if r.CurrentBoot != nil {
		boot = r.CurrentBoot()
	}
	var outcomes []HostOutcome
	for _, d := range snapshot.Sessions {
		if d.IsContainer() {
			continue // containersession.Runner owns container custody
		}
		if ctx.Err() != nil {
			break
		}
		status, seen := byName[d.Name]
		outcome := HostOutcome{Name: d.Name, Action: HostActionNone, Classification: status.Classification}
		var observeErr error
		if !seen {
			observeErr = errors.Join(ErrManager, inventoryErr)
			outcome.Classification = "inventory_unavailable"
		} else if inventoryErr != nil && observedFailure(status.Classification) {
			// Inventory joins per-name failures; attribute it only to the
			// classifications Manager.Status returns with an error.
			observeErr = inventoryErr
		}
		outcome.Action = DecideHost(d, status, observeErr, boot)
		switch outcome.Action {
		case HostActionStart:
			after, err := r.Manager.Start(ctx, d.Name)
			outcome.Classification, outcome.Err = after.Classification, err
		case HostActionStop:
			after, err := r.Manager.Stop(ctx, d.Name)
			outcome.Classification, outcome.Err = after.Classification, err
		default:
			outcome.Err = observeErr
		}
		outcomes = append(outcomes, outcome)
	}
	r.lastGood = outcomes
	r.last = HostPass{Outcomes: append([]HostOutcome(nil), outcomes...)}
	return r.last
}

// observedFailure lists the classifications Manager.observe pairs with an
// error. Anything else in an errored inventory is a successful observation.
func observedFailure(classification string) bool {
	switch classification {
	case "holder_lost", "isolation_unavailable", "config_conflict", "starting", "config_error":
		return true
	}
	return false
}
