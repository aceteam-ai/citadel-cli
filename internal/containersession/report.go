package containersession

import (
	"context"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

// Report states for a container session. They describe what the engine and the
// operator's sleep intent show now; Decide (reconcile.go) is what acts on them.
const (
	StateAwake           = "awake"
	StateAsleep          = "asleep"
	StateSleepIncomplete = "sleep_incomplete"
	StateStoppedClean    = "stopped_clean"
	StateInterrupted     = "interrupted"
	StateTransitional    = "transitional"
	StateNeverStarted    = "never_started"
	StateDisabled        = "disabled"
	StateForeign         = "foreign_container"
	StateObserveFailed   = "observe_failed"
)

// RuntimeContainer is the SessionReport runtime value for these sessions.
const RuntimeContainer = "container"

// ReportState is the pure classification behind Report. A disabled declaration
// reports disabled whatever the engine shows: enabled is the operator's word on
// whether the session should exist, and the engine view is secondary to it.
func ReportState(d declaredsession.Declaration, obs Observed, volume, sleepRequested bool) string {
	switch {
	case !d.Enabled:
		return StateDisabled
	case obs.Exists && !obs.HasRecord:
		return StateForeign
	case obs.Exists && obs.State == "running":
		return StateAwake
	case obs.Exists && sleepRequested:
		// Sleep records the intent first and removes the container last, so
		// a stopped container with the intent set is a sleep that did not
		// finish. It is not woken at boot (Decide), but it is not asleep yet.
		return StateSleepIncomplete
	case obs.Exists && obs.State == "exited" && obs.ExitCode == 0:
		return StateStoppedClean
	case obs.Exists && (obs.State == "exited" || obs.State == "created" || obs.State == "dead"):
		return StateInterrupted
	case obs.Exists:
		return StateTransitional
	case volume:
		return StateAsleep
	default:
		return StateNeverStarted
	}
}

// Report observes every enabled or disabled container declaration once,
// changing nothing. It carries only the declared name, harness, class, mode and
// a fixed state, never a path, image, argv or credential. An engine that cannot
// be read reports observe_failed, never an absence.
func (r *Runner) Report(ctx context.Context, snapshot declaredsession.Snapshot) []declaredsession.SessionReport {
	var out []declaredsession.SessionReport
	for _, d := range snapshot.Sessions {
		if !d.IsContainer() {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		state := StateDisabled
		if d.Enabled {
			obs, err := r.Observe(ctx, d.Name)
			var volume bool
			if err == nil && !obs.Exists {
				volume, err = r.VolumeExists(ctx, d.Name)
			}
			if err != nil {
				state = StateObserveFailed
			} else {
				state = ReportState(d, obs, volume, r.sleepRequested(d.Name))
			}
		}
		out = append(out, declaredsession.SessionReport{
			Name: d.Name, Harness: d.Harness, Class: d.Class, Mode: d.Mode,
			Runtime: RuntimeContainer, State: state,
		})
	}
	return out
}
