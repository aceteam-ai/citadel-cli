package declaredsession

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/procscope"
)

// launchGrace is how long a reservation with no recorded launcher may still be
// in flight. It is far above operationWait, the manager's own readiness bound.
const launchGrace = time.Minute

// Ensure starts an enabled session that is not running, for an unattended
// caller. It never clears a stop marker, never restarts a live holder, and
// refuses whenever the previous holder is not proven absent.
func (m *Manager) Ensure(ctx context.Context, name string) (ManagedStatus, error) {
	return m.change(ctx, name, false, true)
}

// StopDisabled stops a session whose declaration says enabled: false. The
// declaration is the durable veto, so the marker this stop wrote is removed and
// re-enabling the declaration starts it again. A marker that already existed
// (an operator stop or a clean exit) is kept.
func (m *Manager) StopDisabled(ctx context.Context, name string) (ManagedStatus, error) {
	session, err := m.store.OpenSession(name, false)
	if errors.Is(err, os.ErrNotExist) {
		return m.Status(ctx, name)
	}
	if err != nil {
		return ManagedStatus{Name: name, Classification: "holder_lost"}, ErrManager
	}
	defer session.Close()
	guard, err := session.AcquireOperation(ctx)
	if err != nil {
		return ManagedStatus{Name: name, Classification: "stopping"}, err
	}
	defer guard.Close()
	_, declaration, err := m.declaration(name)
	if err != nil {
		return ManagedStatus{Name: name, Classification: "config_error"}, err
	}
	if declaration.Enabled {
		return ManagedStatus{Name: name, Classification: "config_conflict"}, ErrConflict
	}
	status, socket, observeErr := m.observe(ctx, declaration, session)
	unit, _ := ScopeName(name)
	scope, err := m.ops.inspect(ctx, unit)
	if err != nil {
		return status, ErrManager
	}
	if scope.Scope.Name == "" && len(scope.Members) == 0 {
		if observeErr == nil {
			return status, nil // Nothing is running.
		}
		if err := m.retireAbsent(ctx, session); err != nil {
			return status, err
		}
	} else {
		hadMarker := status.StopMarker
		if err := m.stopLocked(ctx, session, declaration, status, socket, false); err != nil {
			return status, err
		}
		marker, present, err := session.ReadStopMarker()
		if err != nil {
			return status, ErrManager
		}
		if present && !hadMarker && session.ClearStopMarker(guard, marker) != nil {
			return status, ErrManager
		}
	}
	status, _, err = m.observe(ctx, declaration, session)
	return status, err
}

// retireAbsent closes out the record of a holder that a reboot, power loss or
// kill removed without cleanup. The caller holds the operation guard. The owner
// guard fences a late holder: it rechecks its reservation after taking that
// guard, so once this record is terminal it refuses to run. A live scope, a
// living holder birth or a recent unrecorded launch all refuse.
func (m *Manager) retireAbsent(ctx context.Context, session *SessionStore) (retErr error) {
	owner, err := session.AcquireOwner(ctx)
	if err != nil {
		return ErrManager
	}
	defer func() {
		if owner.Close() != nil {
			retErr = ErrManager
		}
	}()
	stored, present, err := session.ReadState()
	if err != nil || !present {
		return ErrManager
	}
	unit, _ := ScopeName(stored.Name)
	observation, err := m.ops.inspect(ctx, unit)
	if err != nil || observation.Scope != (procscope.ScopeIdentity{}) || len(observation.Members) != 0 {
		return ErrManager
	}
	if validProcessIdentity(stored.Holder) {
		live, err := m.ops.process(stored.Holder.PID)
		if !errors.Is(err, procscope.ErrProcessGone) && (err != nil || live == processToScope(stored.Holder)) {
			return ErrManager
		}
	} else if !emptyHolderStartingReservation(stored) || time.Since(stored.UpdatedAt) < launchGrace {
		return ErrManager
	}
	socket, err := m.ops.socket(session)
	if err != nil || socket.Present && m.ops.removeSocket(session, socket) != nil {
		return ErrManager
	}
	return session.withRecord(func() error {
		current, present, err := session.ReadState()
		if err != nil || !present || current.Incarnation != stored.Incarnation {
			return ErrManager
		}
		current.Phase, current.Guarantee, current.UpdatedAt = "stopped", "forced_cleanup_no_flush", time.Now()
		return session.writeJSON("state.json", current, MaxStateBytes)
	})
}

// sessionHasRun reports whether a child of this session ever ran. A failed
// relaunch replaces the state record, so earlier console output also counts.
func sessionHasRun(session *SessionStore, state State) bool {
	if state.ChildGeneration != 0 || state.LastExit != nil {
		return true
	}
	tail, err := session.ReadLogTail(ConsoleLog, 1)
	return err == nil && len(tail) != 0
}
