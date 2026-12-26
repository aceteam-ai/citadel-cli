package cirunner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParsePolicyOwnerActive(t *testing.T) {
	p, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: `{"owner_active":{"idle_minutes":10}}`}))
	if err != nil {
		t.Fatal(err)
	}
	if p.OwnerActive == nil || p.OwnerActive.IdleMinutes != 10 {
		t.Fatalf("owner_active not parsed: %+v", p.OwnerActive)
	}
	for _, bad := range []string{`{"owner_active":{"idle_minutes":-1}}`, `{"owner_active":{"idle_minutes":1441}}`, `{"owner_active":{"idle":5}}`} {
		if _, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: bad})); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestOwnerActiveEvaluate(t *testing.T) {
	g := &OwnerActiveGuard{IdleMinutes: 10}
	t0 := time.Unix(1000, 0)
	idle := func(d time.Duration) func() (time.Duration, error) {
		return func() (time.Duration, error) { return d, nil }
	}
	var s ownerActiveState
	if paused, _ := s.evaluate(g, nil, t0); paused {
		t.Fatal("a node with no input reader must leave the guard inert")
	}
	if paused, _ := s.evaluate(&OwnerActiveGuard{}, idle(0), t0); paused {
		t.Fatal("idle_minutes 0 must turn the guard off")
	}
	paused, r := s.evaluate(g, idle(3*time.Minute), t0)
	if !paused || r.Guard != GuardOwnerActive || r.Reading != "input 3m ago" || !r.Since.Equal(t0) {
		t.Fatalf("active owner not paused: %v %+v", paused, r)
	}
	paused, r = s.evaluate(g, func() (time.Duration, error) { return 0, errors.New("no desktop") }, t0.Add(time.Minute))
	if !paused || r.Reading != OwnerInputUnavailable || !r.Since.Equal(t0) {
		t.Fatalf("unreadable input must stay paused with the first since: %v %+v", paused, r)
	}
	if paused, _ := s.evaluate(g, idle(10*time.Minute), t0.Add(2*time.Minute)); paused {
		t.Fatal("did not resume once idle reached the threshold")
	}
	if s.paused {
		t.Fatal("state kept a lifted pause")
	}
}

func TestControllerOwnerActivePauseRetiresIdleAndResumes(t *testing.T) {
	sup := &thermalSupervisor{}
	broker := &thermalBroker{}
	pol, err := ParsePolicy(policyConfig(map[string]string{KeyMaxJobs: "2", KeyGuards: `{"owner_active":{"idle_minutes":10}}`}))
	if err != nil {
		t.Fatal(err)
	}
	idle := 30 * time.Minute
	var readErr error
	ids := 0
	ctl, err := NewController(ControllerConfig{
		Desired:      func() Desired { return Desired{Present: true, Policy: pol} },
		Broker:       broker,
		Supervisor:   sup,
		Provisioning: provisionedState,
		OwnerIdle:    func() (time.Duration, error) { return idle, readErr },
		NewSlotID:    func() string { ids++; return strings.Repeat("b", 7) + string(rune('0'+ids)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ctl.Tick(ctx)
	if sup.armed != 1 {
		t.Fatalf("idle desktop did not arm, armed=%d", sup.armed)
	}
	now := time.Now()
	sup.mu.Lock()
	sup.slots[0].StartedAt = &now
	sup.mu.Unlock()
	ctl.Tick(ctx)
	if sup.armed != 2 {
		t.Fatalf("second slot not armed, armed=%d", sup.armed)
	}

	// Someone sits down: the idle slot goes back, the busy job finishes.
	idle = time.Minute
	ctl.Tick(ctx)
	s := ctl.Snapshot()
	if s.State != StatePaused || len(s.PauseReasons) != 1 || s.PauseReasons[0].Guard != GuardOwnerActive {
		t.Fatalf("active owner did not pause: %+v", s)
	}
	if len(sup.slots) != 1 || sup.slots[0].StartedAt == nil {
		t.Fatalf("pause must retire only the idle slot: %+v", sup.slots)
	}
	if len(broker.releases) != 1 || broker.releases[0] != "retired_idle" {
		t.Fatalf("idle registration not released with a broker reason: %v", broker.releases)
	}

	// An unreadable desktop never counts as idle.
	sup.mu.Lock()
	sup.slots = nil
	sup.mu.Unlock()
	idle, readErr = time.Hour, errors.New("session 0")
	ctl.Tick(ctx)
	if s := ctl.Snapshot(); s.State != StatePaused || s.PauseReasons[0].Reading != OwnerInputUnavailable || sup.armed != 2 {
		t.Fatalf("unreadable input armed or resumed: armed=%d %+v", sup.armed, s)
	}

	readErr = nil
	ctl.Tick(ctx)
	if s := ctl.Snapshot(); s.State != StateActive || s.PauseReasons != nil || sup.armed != 3 {
		t.Fatalf("did not resume once idle: armed=%d %+v", sup.armed, s)
	}
}

func TestControllerOwnerActiveInertWithoutReader(t *testing.T) {
	sup := &thermalSupervisor{}
	pol, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: `{"owner_active":{"idle_minutes":10}}`}))
	if err != nil {
		t.Fatal(err)
	}
	ctl, _ := NewController(ControllerConfig{
		Desired:      func() Desired { return Desired{Present: true, Policy: pol} },
		Broker:       &thermalBroker{},
		Supervisor:   sup,
		Provisioning: provisionedState,
	})
	ctl.Tick(context.Background())
	if s := ctl.Snapshot(); s.State != StateActive || sup.armed != 1 {
		t.Fatalf("a headless node with the guard in policy must keep arming: armed=%d %+v", sup.armed, s)
	}
}

func TestControllerBothGuardsReported(t *testing.T) {
	sup := &thermalSupervisor{}
	pol, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: `{"thermal":{"cpu_max_c":85,"cpu_resume_c":70},"owner_active":{"idle_minutes":5}}`}))
	if err != nil {
		t.Fatal(err)
	}
	ctl, _ := NewController(ControllerConfig{
		Desired:      func() Desired { return Desired{Present: true, Policy: pol} },
		Broker:       &thermalBroker{},
		Supervisor:   sup,
		Provisioning: provisionedState,
		Temperatures: func(ThermalGuard) ThermalReading { return ThermalReading{CPUCelsius: celsius(95)} },
		OwnerIdle:    func() (time.Duration, error) { return 0, nil },
	})
	ctl.Tick(context.Background())
	s := ctl.Snapshot()
	if s.State != StatePaused || len(s.PauseReasons) != 2 || s.PauseReasons[0].Guard != GuardThermal || s.PauseReasons[1].Guard != GuardOwnerActive {
		t.Fatalf("both guards not reported: %+v", s)
	}
	if sup.armed != 0 {
		t.Fatal("armed while paused")
	}
}
