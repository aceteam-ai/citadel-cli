package cirunner

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestPolicyOwnerIdle(t *testing.T) {
	pol, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: `{"owner_active":{"idle_minutes":20}}`}))
	if err != nil {
		t.Fatal(err)
	}
	if pol.OwnerIdle != 20*time.Minute {
		t.Fatalf("idle_minutes not parsed: %v", pol.OwnerIdle)
	}
	pol, err = ParsePolicy(policyConfig(nil))
	if err != nil || pol.OwnerIdle != 0 {
		t.Fatalf("no guard must mean zero: %v %v", pol.OwnerIdle, err)
	}
	for _, bad := range []string{`{"owner_active":{"idle_minutes":-1}}`, `{"owner_active":{"idle_minutes":1441}}`, `{"owner_active":{"idle_minutes":5,"extra":1}}`} {
		if _, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: bad})); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestTickIdleWraps(t *testing.T) {
	if got := tickIdle(5000, 2000); got != 3*time.Second {
		t.Fatalf("plain: %v", got)
	}
	// The 32-bit counter wrapped between the last input and now.
	if got := tickIdle(1000, ^uint32(0)-999); got != 2*time.Second {
		t.Fatalf("wrap: %v", got)
	}
}

func TestEvaluateOwner(t *testing.T) {
	away := func(d time.Duration) func() (time.Duration, bool) {
		return func() (time.Duration, bool) { return d, true }
	}
	unreadable := func() (time.Duration, bool) { return 0, false }
	if v := evaluateOwner(false, 0, unreadable); v.refuse || v.paused {
		t.Fatalf("a dedicated node must not be guarded: %+v", v)
	}
	if v := evaluateOwner(true, 0, away(time.Hour)); !v.refuse {
		t.Fatal("a shared desktop without a positive idle policy must refuse")
	}
	if v := evaluateOwner(true, 10*time.Minute, unreadable); !v.refuse || v.reason.Reading != OwnerReadingUnavailable {
		t.Fatalf("an unreadable idle time must refuse: %+v", v)
	}
	if v := evaluateOwner(true, 10*time.Minute, away(9*time.Minute)); !v.paused || v.reason.Reading != OwnerReadingActive || !v.reason.Since.IsZero() {
		t.Fatalf("a recently used desktop must pause with no time: %+v", v)
	}
	if v := evaluateOwner(true, 10*time.Minute, away(10*time.Minute)); v.paused || v.refuse {
		t.Fatalf("an idle desktop must run: %+v", v)
	}
}

func TestControllerOwnerActivePausesAndResumes(t *testing.T) {
	sup := &thermalSupervisor{}
	broker := &thermalBroker{}
	pol, err := ParsePolicy(policyConfig(map[string]string{KeyMaxJobs: "2", KeyGuards: `{"owner_active":{"idle_minutes":15}}`}))
	if err != nil {
		t.Fatal(err)
	}
	idle := time.Hour
	ids := 0
	ctl, err := NewController(ControllerConfig{
		Desired:       func() Desired { return Desired{Present: true, Policy: pol} },
		Broker:        broker,
		Supervisor:    sup,
		Provisioning:  provisionedState,
		SharedDesktop: true,
		UserIdle:      func() (time.Duration, bool) { return idle, true },
		NewSlotID:     func() string { ids++; return strings.Repeat("b", 7) + string(rune('0'+ids)) },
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

	// The user comes back: no new arm, the idle slot retires and its
	// registration goes back, the busy job keeps running.
	idle = 3 * time.Second
	ctl.Tick(ctx)
	s := ctl.Snapshot()
	if s.State != StatePaused || len(s.PauseReasons) != 1 || s.PauseReasons[0].Guard != GuardOwnerActive ||
		s.PauseReasons[0].Reading != OwnerReadingActive || !s.PauseReasons[0].Since.IsZero() {
		t.Fatalf("active desktop not paused: %+v", s)
	}
	if len(sup.retired) != 1 || len(sup.slots) != 1 || sup.slots[0].StartedAt == nil {
		t.Fatalf("pause must retire only the idle slot: retired=%v slots=%+v", sup.retired, sup.slots)
	}
	if len(broker.releases) != 1 || broker.releases[0] != "retired_idle" {
		t.Fatalf("idle registration not released: %v", broker.releases)
	}
	sup.mu.Lock()
	sup.slots = nil // the busy job finished
	sup.mu.Unlock()
	idle = 14 * time.Minute
	ctl.Tick(ctx)
	if sup.armed != 2 || ctl.Snapshot().State != StatePaused {
		t.Fatal("resumed before the idle threshold")
	}
	idle = 15 * time.Minute
	ctl.Tick(ctx)
	if sup.armed != 3 || ctl.Snapshot().State != StateActive || ctl.Snapshot().PauseReasons != nil {
		t.Fatalf("did not resume after the idle threshold: armed=%d %+v", sup.armed, ctl.Snapshot())
	}
}

func TestControllerSharedDesktopNeedsIdlePolicy(t *testing.T) {
	for name, guards := range map[string]string{
		"absent": "",
		"zero":   `{"owner_active":{"idle_minutes":0}}`,
	} {
		sup := &thermalSupervisor{}
		broker := &thermalBroker{}
		overrides := map[string]string{}
		if guards != "" {
			overrides[KeyGuards] = guards
		}
		pol, err := ParsePolicy(policyConfig(overrides))
		if err != nil {
			t.Fatal(err)
		}
		ctl, _ := NewController(ControllerConfig{
			Desired:       func() Desired { return Desired{Present: true, Policy: pol} },
			Broker:        broker,
			Supervisor:    sup,
			Provisioning:  provisionedState,
			SharedDesktop: true,
			UserIdle:      func() (time.Duration, bool) { return 24 * time.Hour, true },
		})
		ctl.Tick(context.Background())
		s := ctl.Snapshot()
		if s.State != StateRefused || !strings.Contains(s.LastError, "idle_minutes") {
			t.Fatalf("%s: shared desktop without an idle policy: %+v", name, s)
		}
		if broker.mints != 0 || sup.armed != 0 {
			t.Fatalf("%s: armed a slot on a shared desktop without an idle policy", name)
		}
	}
}

func TestControllerSharedDesktopUnreadableIdleRefuses(t *testing.T) {
	sup := &thermalSupervisor{}
	broker := &thermalBroker{}
	pol, err := ParsePolicy(policyConfig(map[string]string{KeyGuards: `{"owner_active":{"idle_minutes":5}}`}))
	if err != nil {
		t.Fatal(err)
	}
	// No UserIdle wired: the default reports no reading.
	ctl, _ := NewController(ControllerConfig{
		Desired:       func() Desired { return Desired{Present: true, Policy: pol} },
		Broker:        broker,
		Supervisor:    sup,
		Provisioning:  provisionedState,
		SharedDesktop: true,
	})
	ctl.Tick(context.Background())
	s := ctl.Snapshot()
	if s.State != StateRefused || len(s.PauseReasons) != 1 || s.PauseReasons[0].Reading != OwnerReadingUnavailable {
		t.Fatalf("unreadable idle time: %+v", s)
	}
	if broker.mints != 0 || sup.armed != 0 {
		t.Fatal("armed a slot without an idle reading")
	}
}
