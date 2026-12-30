package cirunner

import "time"

// GuardOwnerActive is the pause-reason guard name for the shared-desktop
// idle guard (guards.owner_active).
const GuardOwnerActive = "owner_active"

// Owner guard readings. They are fixed words on purpose: the heartbeat never
// carries how long the user has been away, when they last touched the
// machine, or anything about what they did.
const (
	OwnerReadingActive      = "active"
	OwnerReadingUnavailable = "idle_unavailable"
)

// ownerVerdict is the idle guard's answer for one controller pass.
type ownerVerdict struct {
	// refuse means the role is not offered at all on this desktop.
	refuse    bool
	lastError string
	// paused means the user is at the machine: no new slot is armed and idle
	// slots are retired, while busy slots finish their job.
	paused bool
	reason *PauseReason
}

// evaluateOwner applies the shared-desktop rule. A shared desktop runs slots
// only under an explicit positive idle threshold, only while the input idle
// probe answers, and only once the user has been away at least that long.
// Resuming needs no extra memory: any input resets the idle time, so a slot
// arms again only after a full threshold with no input.
func evaluateOwner(shared bool, threshold time.Duration, probe func() (time.Duration, bool)) ownerVerdict {
	if !shared {
		return ownerVerdict{}
	}
	if threshold <= 0 {
		return ownerVerdict{refuse: true, lastError: "this node is a shared desktop; CI slots need guards.owner_active.idle_minutes above zero"}
	}
	idle, ok := probe()
	if !ok || idle < 0 {
		return ownerVerdict{
			refuse:    true,
			lastError: "the desktop idle time could not be read; CI slots refused",
			reason:    &PauseReason{Guard: GuardOwnerActive, Reading: OwnerReadingUnavailable},
		}
	}
	if idle < threshold {
		return ownerVerdict{paused: true, reason: &PauseReason{Guard: GuardOwnerActive, Reading: OwnerReadingActive}}
	}
	return ownerVerdict{}
}

// tickIdle returns the time between two 32-bit millisecond tick counts. The
// counter wraps about every 49.7 days; unsigned subtraction keeps the result
// right across one wrap.
func tickIdle(now, last uint32) time.Duration {
	return time.Duration(now-last) * time.Millisecond
}
