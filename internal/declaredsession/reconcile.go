package declaredsession

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	reconcilePoll   = 5 * time.Second
	reconcileSafety = time.Minute
	reconcileAction = 2 * time.Minute
	retryMinimum    = 5 * time.Second
	retryMaximum    = 5 * time.Minute
	// A holder that lived this long was healthy; its next loss starts fresh.
	retryReset = 10 * time.Minute
)

type sessionManager interface {
	Status(context.Context, string) (ManagedStatus, error)
	Ensure(context.Context, string) (ManagedStatus, error)
	StopDisabled(context.Context, string) (ManagedStatus, error)
}

type retry struct {
	revision string
	delay    time.Duration
	next     time.Time
	pending  bool // an action is still wanted after next
}

// Reconciler converges host-process sessions to sessions.yaml. It is level
// triggered: every pass reads the live state again, and Manager proves custody
// before each action, so a repeated or raced pass is harmless. It runs in one
// goroutine and owns no session process, so ending it stops nothing.
type Reconciler struct {
	manager  sessionManager
	load     func() (Snapshot, error)
	root     string
	now      func() time.Time
	logf     func(string, ...any)
	lastGood Snapshot
	reported map[string]string
	retries  map[string]*retry
}

func NewReconciler(manager *Manager, logf func(string, ...any)) *Reconciler {
	return newReconciler(manager, manager.store.LoadConfig, manager.store.NodeDir(), logf)
}

func newReconciler(manager sessionManager, load func() (Snapshot, error), root string, logf func(string, ...any)) *Reconciler {
	return &Reconciler{manager: manager, load: load, root: root, now: time.Now, logf: logf, reported: map[string]string{}, retries: map[string]*retry{}}
}

// Run reconciles at once, then whenever the configuration or a session record
// changes, a retry falls due, or the safety interval passes.
func (r *Reconciler) Run(ctx context.Context) {
	ticker := time.NewTicker(reconcilePoll)
	defer ticker.Stop()
	for {
		// Taken before the pass: a change during it triggers another one.
		seen, started := r.fingerprint(), r.now()
		r.Pass(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			if r.now().Sub(started) >= reconcileSafety || r.retryDue() || r.fingerprint() != seen {
				break
			}
		}
	}
}

// fingerprint covers the configuration and each session's durable records. The
// holder replaces those files on every lifecycle change, so this is also how a
// holder event reaches the worker.
func (r *Reconciler) fingerprint() string {
	var out strings.Builder
	add := func(path string) {
		if info, err := os.Lstat(path); err == nil {
			fmt.Fprintf(&out, "%d:%d", info.ModTime().UnixNano(), info.Size())
		}
		out.WriteByte('|')
	}
	add(filepath.Join(r.root, "sessions.yaml"))
	for _, d := range r.lastGood.Sessions {
		if !d.IsContainer() {
			add(filepath.Join(r.root, "sessions", d.Name, "state.json"))
			add(filepath.Join(r.root, "sessions", d.Name, "stop.json"))
		}
	}
	return out.String()
}

func (r *Reconciler) retryDue() bool {
	for _, entry := range r.retries {
		if entry.pending && !r.now().Before(entry.next) {
			return true
		}
	}
	return false
}

// Pass applies one round. A configuration that does not load changes nothing:
// the last good set stays in force and every session is left alone.
func (r *Reconciler) Pass(ctx context.Context) {
	snapshot, err := r.load()
	if err != nil {
		r.report("", "config_error", err)
		return
	}
	r.report("", "", nil)
	r.lastGood = snapshot
	declared := map[string]bool{"": true}
	for _, d := range snapshot.Sessions {
		if ctx.Err() != nil {
			return
		}
		if d.IsContainer() {
			continue // containersession.Runner owns their custody.
		}
		declared[d.Name] = true
		actionCtx, cancel := context.WithTimeout(ctx, reconcileAction)
		status, err := r.converge(actionCtx, d)
		cancel()
		if ctx.Err() != nil {
			return
		}
		r.report(d.Name, status.Classification, err)
	}
	// A removed declaration is not a stop request. Its holder keeps running.
	for name := range r.reported {
		if !declared[name] {
			delete(r.reported, name)
			delete(r.retries, name)
		}
	}
}

func (r *Reconciler) converge(ctx context.Context, d Declaration) (ManagedStatus, error) {
	status, err := r.manager.Status(ctx, d.Name)
	action := reconcileActionFor(d, status, err)
	entry := r.retries[d.Name]
	if entry == nil || entry.revision != d.Revision {
		entry = &retry{revision: d.Revision}
		r.retries[d.Name] = entry
	}
	now := r.now()
	if action == actionNone {
		entry.pending = false
		if status.Classification == "running" && now.Sub(status.State.StartedAt) >= retryReset {
			entry.delay = 0
		}
		return status, err
	}
	if now.Before(entry.next) {
		entry.pending = true
		return status, err
	}
	// The delay grows on every attempt, not only on an error: a holder that
	// starts and then dies at once must not be relaunched in a tight loop.
	entry.delay = min(max(entry.delay*2, retryMinimum), retryMaximum)
	if action == actionStop {
		status, err = r.manager.StopDisabled(ctx, d.Name)
	} else {
		status, err = r.manager.Ensure(ctx, d.Name)
	}
	entry.next, entry.pending = r.now().Add(entry.delay), err != nil
	return status, err
}

type reconcileVerb int

const (
	actionNone reconcileVerb = iota
	actionEnsure
	actionStop
)

// reconcileActionFor decides from the observation alone. Drift, an outdated
// holder and a stop marker are reports for the operator, never a restart.
func reconcileActionFor(d Declaration, status ManagedStatus, err error) reconcileVerb {
	if !d.Enabled {
		if err == nil && oneOf(status.Classification, "disabled", "not_started") || status.Classification == "isolation_unavailable" {
			return actionNone
		}
		if err == nil && status.StopMarker && oneOf(status.Classification, "stopped", "stopped_clean", "recovery_incomplete") {
			return actionNone
		}
		return actionStop
	}
	if status.StopMarker || d.Mode != "interactive" {
		return actionNone
	}
	switch status.Classification {
	case "not_started", "stopped", "isolation_unavailable":
		return actionEnsure
	case "holder_lost", "starting":
		// Ensure proceeds only if the old holder is proven absent (a reboot or
		// power loss); a surviving child keeps this state for the operator.
		if err != nil {
			return actionEnsure
		}
	}
	return actionNone
}

// report logs a session's state once per change, so a persistent fault is
// visible without repeating every pass. It never carries argv or console data.
func (r *Reconciler) report(name, state string, err error) {
	if r.reported[name] == state {
		return
	}
	r.reported[name] = state
	subject := "declared sessions"
	if name != "" {
		subject = "declared session " + name
	}
	if state == "" {
		state = "configuration accepted"
	}
	if err != nil {
		r.logf("%s: %s: %v", subject, state, err)
		return
	}
	r.logf("%s: %s", subject, state)
}
