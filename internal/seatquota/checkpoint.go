package seatquota

import "time"

// CadenceCheckpoint contains scheduling metadata only, never credentials or
// quota allowance. It is an inert value for a future caller to persist before
// I/O. Restoring it is not execution admission or proof of vendor identity.
type CadenceCheckpoint struct {
	Version         int       `json:"version"`
	SeatRef         string    `json:"seat_ref"`
	Provider        string    `json:"provider"`
	LastAttempt     time.Time `json:"last_attempt"`
	LastObservation time.Time `json:"last_observation"`
	LastClock       time.Time `json:"last_clock"`
	InFlight        bool      `json:"in_flight"`
}

// Checkpoint copies the model under its lock. No storage is read or written.
func (c *ReadCadence) Checkpoint() CadenceCheckpoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return CadenceCheckpoint{
		Version: 1, SeatRef: c.seat, Provider: c.provider,
		LastAttempt: c.lastAttempt.UTC(), LastObservation: c.lastObservation.UTC(),
		LastClock: c.lastClock.UTC(), InFlight: c.active != nil,
	}
}

// RestoreReadCadence reconstructs supplied state for the expected binding. A
// future execution caller must exclusively load the latest durable state,
// validate ownership and prove a previous collector has stopped. This helper
// cannot detect replay of an older checkpoint; an interrupted token is never
// resumed.
func RestoreReadCadence(seat, provider string, saved CadenceCheckpoint, now time.Time) (*ReadCadence, error) {
	c, err := NewReadCadence(seat, provider)
	if err != nil || saved.Version != 1 || saved.SeatRef != seat || saved.Provider != provider || !validReceiptTime(now) {
		return nil, ErrInput
	}
	if saved.LastClock.IsZero() {
		if !saved.LastAttempt.IsZero() || !saved.LastObservation.IsZero() || saved.InFlight {
			return nil, ErrInput
		}
	} else {
		if !validReceiptTime(saved.LastClock) || saved.LastClock.After(now) {
			return nil, ErrInput
		}
		for _, at := range []time.Time{saved.LastAttempt, saved.LastObservation} {
			if !at.IsZero() && (!validReceiptTime(at) || at.After(saved.LastClock)) {
				return nil, ErrInput
			}
		}
	}
	if saved.InFlight && saved.LastAttempt.IsZero() {
		return nil, ErrInput
	}
	if provider != "codex" && provider != "muse" && !saved.LastAttempt.IsZero() {
		return nil, ErrInput
	}
	// There is no transferable active token. Preserve the attempt floor but
	// treat an interrupted attempt as failed; do not invent an observation.
	c.lastAttempt = saved.LastAttempt.UTC()
	c.lastObservation = saved.LastObservation.UTC()
	c.lastClock = now.UTC()
	return c, nil
}
