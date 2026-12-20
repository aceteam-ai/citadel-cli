package reconcile

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Config gates and tunes the reconcile loop. The zero value is DISABLED — a
// node only reconciles if it explicitly opts in (Enabled == true). This keeps
// existing nodes completely unaffected until they choose remote management.
type Config struct {
	// Enabled turns the reconcile loop on. DISABLED BY DEFAULT. The loop must
	// never be started unconditionally from the worker/serve path; wiring it is
	// gated behind this flag (see the package doc / PR notes).
	Enabled bool

	// Interval is the pull-reconcile period. Zero defaults to DefaultInterval.
	Interval time.Duration

	// MinInterval is the debounce floor: two reconcile passes (whether from the
	// ticker or a push nudge) are never run closer together than this. Zero
	// defaults to DefaultMinInterval.
	MinInterval time.Duration

	// Node is the reporting node identifier (device identity) stamped into the
	// actual-state report.
	Node string
}

const (
	// DefaultInterval is the default pull-reconcile period.
	DefaultInterval = 5 * time.Minute
	// DefaultMinInterval is the default debounce floor between passes.
	DefaultMinInterval = 10 * time.Second
)

func (c Config) interval() time.Duration {
	if c.Interval <= 0 {
		return DefaultInterval
	}
	return c.Interval
}

func (c Config) minInterval() time.Duration {
	if c.MinInterval <= 0 {
		return DefaultMinInterval
	}
	return c.MinInterval
}

// Reconciler runs one full pass: Fetch desired -> Reconcile -> Apply -> report
// ActualState. It is the unit the Loop drives, and is independently callable
// for a one-shot reconcile (e.g. from a push-nudge job handler).
type Reconciler struct {
	Provider DesiredStateProvider
	Ops      ModuleOps
	Node     string

	// RefuseFullWipe is a safety belt against an empty/misconfigured control
	// plane. When true, a SUCCESSFUL fetch that yields ZERO desired modules while
	// the node still has installed modules is REFUSED (the pass errors and applies
	// nothing) instead of letting the authoritative engine uninstall every module.
	// A refused pass STILL reports its observed actual state (#733): the guard
	// blocks the destructive apply, not the report.
	// A fetch FAILURE is already safe (it aborts before the diff); this guards the
	// distinct "empty backend storage returns 200 with no modules" foot-gun. The
	// live wiring sets it true; it is off in the zero value so existing engine
	// tests keep the raw authoritative semantics.
	RefuseFullWipe bool

	// Health tracks the full-wipe-guard refusal state across passes
	// (citadel-cli#742): ReconcileOnce reports every pass outcome to it via
	// Observe, so the throttled-log + queryable-state behavior applies
	// uniformly to the periodic Loop, a one-shot push-nudge (HandleReconcileJob),
	// and direct test calls alike -- there is exactly one call site
	// (ReconcileOnce) feeding it. Always non-nil after NewReconciler; safe to
	// call on a zero-value Reconciler too (Observe/State are nil-receiver-safe).
	Health *HealthTracker
}

// NewReconciler builds a Reconciler with a default (silent) HealthTracker.
// Callers that want the throttled log to actually print (e.g. the live
// worker path) should replace Health with reconcile.NewHealthTracker(logf)
// after construction.
func NewReconciler(p DesiredStateProvider, ops ModuleOps, node string) *Reconciler {
	return &Reconciler{Provider: p, Ops: ops, Node: node, Health: NewHealthTracker(nil)}
}

// ReconcileOnce performs a single end-to-end pass. It returns the plan that was
// applied and the apply result. Per-module failures are inside ApplyResult (and
// reported back as Health == HealthError); a returned error is reserved for
// pass-level failures (fetch failed, list failed, context cancelled).
func (r *Reconciler) ReconcileOnce(ctx context.Context) (plan Plan, applyRes ApplyResult, err error) {
	// Report every pass outcome to Health (citadel-cli#742), regardless of
	// which return path below fires. A deferred func (rather than a call at
	// each return) is what makes this unconditional without touching every
	// return statement, and it is safe to read the named returns here: Go
	// assigns them before running deferred funcs.
	defer func() { r.Health.Observe(err) }()

	desired, err := r.Provider.Fetch(ctx)
	if err != nil {
		return Plan{}, ApplyResult{}, err
	}

	actual, err := r.Ops.ListInstalled(ctx)
	if err != nil {
		return Plan{}, ApplyResult{}, err
	}

	// Full-wipe guard: refuse to converge to an empty desired set while modules
	// are installed (likely an empty/misconfigured control plane), rather than
	// uninstalling everything the node runs.
	//
	// An empty desired set with modules installed splits into two situations
	// that must NOT be treated the same way (#733 root cause):
	//
	//   - UNMANAGED: the control plane has never assigned this node ANY desired
	//     state (DesiredState.NeverManaged, see its doc: Revision is the zero
	//     value the control plane serves only when it holds no
	//     fabric_node_module_desired row for this node at all, live or
	//     soft-deleted). There is nothing to refuse: the node was never told to
	//     converge to anything, so this is not a misconfiguration, it is a node
	//     that is simply not under declarative module management yet, true of
	//     essentially every node today, since nothing yet writes that durable
	//     store (aceteam#4273's deferred follow-up; see PR description). Treating
	//     this as an error made the guard trip every single pass forever (4574+
	//     times over 5+ days on a dev node, which was never assigned anything).
	//   - MANAGED: the control plane DOES have a revision history for this node
	//     (it was assigned modules at some point) and is now serving zero. That
	//     is the genuine "empty/misconfigured control plane" foot-gun this guard
	//     exists for, so refuse and error, exactly as before.
	//
	// Both situations still refuse to APPLY: neither calls Reconcile/Apply below,
	// so neither can produce an uninstall plan. Only whether the refusal is
	// logged as an error differs. Refusing to APPLY is also not a reason to stop
	// OBSERVING (#733): both situations still report the observed actual state.
	emptyWithModulesInstalled := r.RefuseFullWipe && len(desired.Modules) == 0 && len(actual) > 0
	if emptyWithModulesInstalled && !desired.NeverManaged() {
		// %w wraps ErrFullWipeRefused (citadel-cli#742) so callers can identify
		// a guard refusal via errors.Is instead of matching this message text;
		// the message itself is unchanged (TestRefuseFullWipeBlocksEmptyDesiredWithInstalled
		// still substring-matches "refusing empty desired state").
		guardErr := fmt.Errorf(
			"%w: refusing empty desired state with %d module(s) installed (possible control-plane misconfiguration)", ErrFullWipeRefused, len(actual))
		// Report the state the guard OBSERVED (no re-listing: `actual` is that
		// state, and a re-list would repeat a per-module container inspection
		// sweep on every refused pass).
		//
		// AppliedRevision is deliberately LEFT EMPTY here, unlike the converge
		// path below: the node did not apply this revision, it refused it.
		// Stamping it would report a convergence that never happened.
		reportErr := r.Provider.Report(ctx, ActualState{Node: r.Node, Modules: actual})
		// The guard error comes first so the refusal stays the headline; a report
		// failure is additive, never a reason to hide the refusal.
		return Plan{}, ApplyResult{}, errors.Join(guardErr, reportErr)
	}

	if !emptyWithModulesInstalled {
		plan, err = Reconcile(ctx, desired, actual)
		if err != nil {
			return Plan{}, ApplyResult{}, err
		}
		applyRes, err = Apply(ctx, r.Ops, plan)
		if err != nil {
			return plan, applyRes, err
		}
	}
	// else: an unmanaged node with modules installed. Nothing was ever assigned,
	// so there is nothing to converge: plan/applyRes stay zero-valued (an
	// empty, successful pass) and execution falls through to report the observed
	// actual state below, same as any other converged pass.

	// Report actual state back (best-effort: a report failure does not undo a
	// successful converge, but it IS surfaced to the caller).
	report, err := BuildActualState(ctx, r.Ops, applyRes.Errors, r.Node)
	if err != nil {
		return plan, applyRes, err
	}
	// Revision handshake: echo the desired revision the node just converged to
	// (or, for the unmanaged no-op above, the "never managed" revision it
	// correctly did nothing with). Set unconditionally (even on partial
	// per-module failure): the node HAS processed this revision; failures
	// surface per-module as Health == HealthError.
	report.AppliedRevision = desired.Revision
	if err := r.Provider.Report(ctx, report); err != nil {
		return plan, applyRes, err
	}

	return plan, applyRes, nil
}

// Loop drives a Reconciler on a configurable pull interval and accepts push
// nudges for an immediate pass. Config.Enabled gates Run; the live worker
// enables it when its pull prerequisites and kill switch permit.
type Loop struct {
	cfg  Config
	rec  *Reconciler
	nudg chan struct{}

	mu       sync.Mutex
	lastPass time.Time

	// now is injectable for deterministic debounce tests; defaults to time.Now.
	now func() time.Time
}

// NewLoop builds a reconcile loop. The returned loop does nothing until Run is
// called, and Run is a no-op when cfg.Enabled is false.
func NewLoop(cfg Config, rec *Reconciler) *Loop {
	return &Loop{
		cfg:  cfg,
		rec:  rec,
		nudg: make(chan struct{}, 1),
		now:  time.Now,
	}
}

// Health returns the underlying Reconciler's HealthTracker (citadel-cli#742),
// so a caller wiring the heartbeat (cmd/work.go) can read the queryable
// full-wipe-guard state without reaching into the unexported rec field. Nil
// when the Loop was built with a nil Reconciler (e.g. NewLoop(cfg, nil) in
// tests); State()/Observe() on a nil *HealthTracker are themselves no-ops, so
// callers do not need to nil-check the result before calling State().
func (l *Loop) Health() *HealthTracker {
	if l == nil || l.rec == nil {
		return nil
	}
	return l.rec.Health
}

// Nudge requests an immediate reconcile pass. It is non-blocking and coalescing:
// multiple nudges before the next pass collapse into one. This is the push path
// (a `reconcile` job on the node queue triggers Nudge).
func (l *Loop) Nudge() {
	select {
	case l.nudg <- struct{}{}:
	default:
		// A pass is already pending; coalesce.
	}
}

// Run drives the loop until ctx is cancelled. It returns immediately (nil) when
// the loop is disabled, so callers can wire it unconditionally and rely on the
// flag for the off switch. Each pass — ticker or nudge — is debounced to
// Config.MinInterval. Per-pass errors are returned via the onPass callback if
// set; the loop itself only stops on ctx cancellation.
func (l *Loop) Run(ctx context.Context, onPass func(Plan, ApplyResult, error)) error {
	if !l.cfg.Enabled {
		return nil
	}

	ticker := time.NewTicker(l.cfg.interval())
	defer ticker.Stop()

	var delayed *time.Timer
	var delayedC <-chan time.Time
	defer func() {
		if delayed != nil {
			delayed.Stop()
		}
	}()
	runPass := func(fromNudge bool) {
		if !l.allow() {
			// A nudge inside the debounce floor must still run after the floor.
			// Dropping it here would defer a deploy until the next pull tick.
			if fromNudge && delayed == nil {
				delayed = time.NewTimer(l.delayUntilAllowed())
				delayedC = delayed.C
			}
			return
		}
		if delayed != nil {
			delayed.Stop()
			delayed = nil
			delayedC = nil
		}
		// Nudges already queued for this pass are satisfied by this pass.
		select {
		case <-l.nudg:
		default:
		}
		plan, res, err := l.rec.ReconcileOnce(ctx)
		if onPass != nil {
			onPass(plan, res, err)
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			runPass(false)
		case <-l.nudg:
			runPass(true)
		case <-delayedC:
			delayed = nil
			delayedC = nil
			runPass(true)
		}
	}
}

// allow enforces the debounce floor: it returns true (and stamps the pass time)
// only if at least Config.MinInterval has elapsed since the last allowed pass.
func (l *Loop) allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if !l.lastPass.IsZero() && now.Sub(l.lastPass) < l.cfg.minInterval() {
		return false
	}
	l.lastPass = now
	return true
}

func (l *Loop) delayUntilAllowed() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	remaining := l.lastPass.Add(l.cfg.minInterval()).Sub(l.now())
	if remaining < 0 {
		return 0
	}
	return remaining
}
