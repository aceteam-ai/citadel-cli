package cirunner

import (
	"fmt"
	"time"
)

// GuardOwnerActive is the pause-reason guard name for the idle-only guard.
const GuardOwnerActive = "owner_active"

// OwnerInputUnavailable is the reading reported when this node has an input
// reader but it could not say how long the person at it has been away.
const OwnerInputUnavailable = "input_unavailable"

// MaxOwnerIdleMinutes bounds guards.owner_active.idle_minutes.
const MaxOwnerIdleMinutes = 1440

// OwnerActiveGuard is the parsed owner_active block: slots are offered only
// after the person at the desktop has given no input for IdleMinutes. Zero
// turns the guard off.
type OwnerActiveGuard struct {
	IdleMinutes int
}

func (g *OwnerActiveGuard) validate() error {
	if g.IdleMinutes < 0 || g.IdleMinutes > MaxOwnerIdleMinutes {
		return fmt.Errorf("ci-runner policy: invalid owner_active idle_minutes")
	}
	return nil
}

// ownerActiveState remembers when the current owner-active pause began.
type ownerActiveState struct {
	paused bool
	since  time.Time
}

// evaluate applies one input-idle reading. A guard that is off, or a node
// with no input reader (read == nil: a headless dedicated node), never
// pauses. A reader that fails pauses: an unknown idle time is never idle.
// The pause lifts on the first reading at or past the threshold, since the
// threshold itself is the hysteresis.
func (s *ownerActiveState) evaluate(g *OwnerActiveGuard, read func() (time.Duration, error), now time.Time) (bool, *PauseReason) {
	if g == nil || g.IdleMinutes == 0 || read == nil {
		*s = ownerActiveState{}
		return false, nil
	}
	reading := ""
	idle, err := read()
	switch {
	case err != nil:
		reading = OwnerInputUnavailable
	case idle < 0:
		reading = OwnerInputUnavailable
	case idle < time.Duration(g.IdleMinutes)*time.Minute:
		reading = fmt.Sprintf("input %dm ago", int(idle/time.Minute))
	default:
		*s = ownerActiveState{}
		return false, nil
	}
	if !s.paused {
		s.paused = true
		s.since = now
	}
	return true, &PauseReason{Guard: GuardOwnerActive, Reading: reading, Since: s.since}
}
