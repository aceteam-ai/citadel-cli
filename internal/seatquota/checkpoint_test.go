package seatquota

import (
	"encoding/json"
	"sync"
	"testing"
	"time"
)

func TestReadCadenceCheckpointKeepsInterruptedAttemptFloor(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	original, _ := NewReadCadence("seat-a", "codex")
	token, _ := original.Begin(at, false, 0)
	saved := original.Checkpoint()
	if !saved.InFlight || !saved.LastAttempt.Equal(at) {
		t.Fatal("checkpoint lost the attempt", saved)
	}
	// Exercise the same value after serialization without a filesystem or
	// vendor process. The caller still owns atomic persistence before I/O.
	raw, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	var decoded CadenceCheckpoint
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreReadCadence("seat-a", "codex", decoded, at.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if restored.Snapshot().InFlight {
		t.Fatal("an interrupted attempt became a live token")
	}
	if err := restored.Complete(token, at, at.Add(10*time.Second)); err != ErrInput {
		t.Fatal("old model token completed the restored model", err)
	}
	if _, ok := restored.Begin(at.Add(59*time.Second), true, 0); ok {
		t.Fatal("reconstruction erased the failed/interrupted attempt floor")
	}
	if _, ok := restored.Begin(at.Add(time.Minute), true, 0); !ok {
		t.Fatal("retained attempt floor never released")
	}
}

func TestReadCadenceCheckpointRetainsObservationsAndClock(t *testing.T) {
	at := time.Date(2030, 1, 1, 1, 0, 0, 0, time.FixedZone("fixture", 3600))
	c, _ := NewReadCadence("seat-a", "muse")
	token, _ := c.Begin(at, false, 0)
	if err := c.Observe(at.Add(20*time.Second), at.Add(20*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := c.Complete(token, at.Add(10*time.Second), at.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	saved := c.Checkpoint()
	if saved.LastClock.Location() != time.UTC || saved.LastAttempt.Location() != time.UTC || saved.LastObservation.Location() != time.UTC {
		t.Fatal("checkpoint times are not canonical UTC", saved)
	}
	restored, err := RestoreReadCadence("seat-a", "muse", saved, at.Add(40*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	saved.LastObservation, saved.LastAttempt = time.Time{}, time.Time{}
	if got := restored.Snapshot(); !got.LastObservation.Equal(at.Add(20*time.Second)) || !got.LastAttempt.Equal(at) {
		t.Fatal("restoration lost receipt order or retained mutable state", got)
	}
	if err := restored.Observe(at, at.Add(39*time.Second)); err != ErrInput {
		t.Fatal("clock rolled back past the restore clock", err)
	}
	if _, ok := restored.Begin(at.Add(140*time.Second), true, 0); ok {
		t.Fatal("fresh observation boundary lost after restore")
	}
	if _, ok := restored.Begin(at.Add(141*time.Second), true, 0); !ok {
		t.Fatal("aging observation never permits another attempt")
	}
}

func TestReadCadenceCheckpointKeepsFailedIdleDeadline(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	c, _ := NewReadCadence("seat-a", "muse")
	token, _ := c.Begin(at, false, 0)
	if err := c.Complete(token, time.Time{}, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreReadCadence("seat-a", "muse", c.Checkpoint(), at.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !restored.Snapshot().LastObservation.IsZero() {
		t.Fatal("failed attempt became a quota observation")
	}
	if _, ok := restored.Begin(at.Add(15*time.Minute-time.Nanosecond), false, 0); ok {
		t.Fatal("reconstruction erased the idle deadline")
	}
	if _, ok := restored.Begin(at.Add(15*time.Minute), false, 0); !ok {
		t.Fatal("restored idle deadline never released")
	}
}

func TestReadCadenceCheckpointRejectsInvalidState(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	c, _ := NewReadCadence("seat-a", "codex")
	c.Begin(at, false, 0)
	if err := c.Observe(at.Add(time.Second), at.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	good := c.Checkpoint()
	for name, mutate := range map[string]func(*CadenceCheckpoint){
		"version":       func(s *CadenceCheckpoint) { s.Version++ },
		"seat":          func(s *CadenceCheckpoint) { s.SeatRef = "seat-b" },
		"provider":      func(s *CadenceCheckpoint) { s.Provider = "muse" },
		"no clock":      func(s *CadenceCheckpoint) { s.LastClock = time.Time{} },
		"future clock":  func(s *CadenceCheckpoint) { s.LastClock = at.Add(time.Hour) },
		"future read":   func(s *CadenceCheckpoint) { s.LastAttempt = at.Add(time.Hour) },
		"future push":   func(s *CadenceCheckpoint) { s.LastObservation = at.Add(time.Hour) },
		"no attempt":    func(s *CadenceCheckpoint) { s.LastAttempt = time.Time{} },
		"invalid read":  func(s *CadenceCheckpoint) { s.LastAttempt = time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC) },
		"invalid clock": func(s *CadenceCheckpoint) { s.LastClock = time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC) },
		"invalid push":  func(s *CadenceCheckpoint) { s.LastObservation = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) },
	} {
		t.Run(name, func(t *testing.T) {
			saved := good
			mutate(&saved)
			if got, err := RestoreReadCadence("seat-a", "codex", saved, at.Add(3*time.Second)); err != ErrInput || got != nil {
				t.Fatalf("invalid supplied state restored: %+v %v", got, err)
			}
		})
	}
	for _, now := range []time.Time{time.Time{}, at, time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)} {
		if got, err := RestoreReadCadence("seat-a", "codex", good, now); err != ErrInput || got != nil {
			t.Fatal("invalid or rolled-back restore clock accepted", err)
		}
	}
	if got, err := RestoreReadCadence("", "codex", good, at.Add(time.Minute)); err != ErrInput || got != nil {
		t.Fatal("untrusted binding was substituted from saved state", err)
	}
}

func TestReadCadenceCheckpointFreshAndTurnOnly(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, provider := range []string{"codex", "muse", "claude", "copilot"} {
		c, _ := NewReadCadence("seat-a", provider)
		fresh := c.Checkpoint()
		restored, err := RestoreReadCadence("seat-a", provider, fresh, at)
		if err != nil || !restored.Snapshot().LastObservation.IsZero() {
			t.Fatal("fresh checkpoint invented a quota receipt", provider, err)
		}
		if provider == "codex" || provider == "muse" {
			continue
		}
		if err := c.Observe(at, at); err != nil {
			t.Fatal(err)
		}
		saved := c.Checkpoint()
		restored, err = RestoreReadCadence("seat-a", provider, saved, at)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := restored.Begin(at.Add(time.Hour), true, 0); ok {
			t.Fatal("turn-only provider gained idle reads", provider)
		}
		saved.LastAttempt = at
		if _, err := RestoreReadCadence("seat-a", provider, saved, at); err != ErrInput {
			t.Fatal("impossible turn-only idle attempt restored", provider)
		}
	}
}

func TestReadCadenceCheckpointConcurrentSnapshots(t *testing.T) {
	at := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	c, _ := NewReadCadence("seat-a", "codex")
	var readers sync.WaitGroup
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for j := 0; j < 20; j++ {
				if _, err := RestoreReadCadence("seat-a", "codex", c.Checkpoint(), at.Add(time.Hour)); err != nil {
					t.Error("inconsistent snapshot during transition", err)
				}
			}
		}()
	}
	for i := 0; i < 10; i++ {
		now := at.Add(time.Duration(i) * time.Minute)
		token, ok := c.Begin(now, true, 0)
		if !ok {
			t.Fatal("synthetic attempt unexpectedly refused")
		}
		if err := c.Complete(token, time.Time{}, now); err != nil {
			t.Fatal(err)
		}
	}
	readers.Wait()
}
