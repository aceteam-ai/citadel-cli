package platform

import (
	"errors"
	"testing"
	"time"
)

func TestThrottlePresets(t *testing.T) {
	want := map[string]throttleConditions{
		"none":    {Offline: false, Latency: 0, DownloadThroughput: -1, UploadThroughput: -1},
		"offline": {Offline: true, Latency: 0, DownloadThroughput: -1, UploadThroughput: -1},
		"slow_3g": {Offline: false, Latency: 2000, DownloadThroughput: 50000, UploadThroughput: 50000},
		"fast_4g": {Offline: false, Latency: 165, DownloadThroughput: 1012500, UploadThroughput: 168750},
	}
	if len(throttlePresets) != len(want) {
		t.Fatalf("table has %d presets, want %d", len(throttlePresets), len(want))
	}
	for name, conditions := range want {
		if throttlePresets[name] != conditions {
			t.Errorf("%s = %+v, want %+v", name, throttlePresets[name], conditions)
		}
		if err := ValidateThrottlePreset(name); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
	for _, bad := range []string{"", "Offline", "5g"} {
		if ValidateThrottlePreset(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSetThrottleStatusAndRefusals(t *testing.T) {
	d := NewDispatchFixture(t, false)
	m := d.Manager
	st, err := m.StartSession("https://app.test/")
	if err != nil {
		t.Fatal(err)
	}
	if st.Throttle != ThrottleNone || st.NetworkThrottle != NetworkThrottleV1 {
		t.Fatalf("start status: %q %q", st.Throttle, st.NetworkThrottle)
	}
	emulations := func() int {
		n := 0
		for _, call := range d.Calls("a") {
			if call == "Network.emulateNetworkConditions" {
				n++
			}
		}
		return n
	}
	if st, err = m.SetThrottle(st.ID, ThrottleNone); err != nil || st.Throttle != ThrottleNone || emulations() != 0 {
		t.Fatalf("clearing nothing: %q %v, %d calls", st.Throttle, err, emulations())
	}
	if _, err := m.SetThrottle(st.ID, "5g"); err == nil || emulations() != 0 {
		t.Fatalf("unknown preset: %v, %d calls", err, emulations())
	}
	s, _ := m.sessionForAction(st.ID)
	if st, err = m.SetThrottle(st.ID, "slow_3g"); err != nil || st.Throttle != "slow_3g" {
		t.Fatalf("slow_3g: %q %v", st.Throttle, err)
	}
	first := s.throttle
	if st, err = m.SetThrottle(st.ID, "offline"); err != nil || st.Throttle != "offline" || s.throttle != first {
		t.Fatalf("offline on the same connection: %q %v", st.Throttle, err)
	}
	if _, err := m.Handoff(st.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetThrottle(st.ID, ThrottleNone); !errors.Is(err, ErrHandedOff) {
		t.Fatalf("while a human drives: %v", err)
	}
	if _, err := m.Resume(st.ID); err != nil {
		t.Fatal(err)
	}
	if st, err = m.SetThrottle(st.ID, ThrottleNone); err != nil || st.Throttle != ThrottleNone || emulations() != 3 {
		t.Fatalf("none: %q %v, %d calls", st.Throttle, err, emulations())
	}
}

// The browser drops the emulation with the connection, so status must too.
func TestThrottleWithdrawnWhenItsConnectionEnds(t *testing.T) {
	m := NewDispatchFixture(t, false).Manager
	st, err := m.StartSession("https://app.test/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetThrottle(st.ID, "offline"); err != nil {
		t.Fatal(err)
	}
	s, _ := m.sessionForAction(st.ID)
	s.mu.Lock()
	ws := s.throttle.conn.ws
	s.mu.Unlock()
	_ = ws.Close()
	if !waitEffectProbe(5*time.Second, func() bool {
		now, _ := m.SessionStatus(st.ID)
		return now.Throttle == ThrottleNone
	}) {
		t.Fatal("status still reports a throttle nothing holds")
	}
	if st, err := m.SetThrottle(st.ID, "fast_4g"); err != nil || st.Throttle != "fast_4g" {
		t.Fatalf("set again: %q %v", st.Throttle, err)
	}
}

func TestThrottleFollowsTheActiveTrackedPage(t *testing.T) {
	d := NewDispatchFixture(t, true)
	st, err := d.Manager.StartSession("https://app.test/")
	if err != nil {
		t.Fatal(err)
	}
	if st, err = d.Manager.SetThrottle(st.ID, "offline"); err != nil || st.Throttle != "offline" {
		t.Fatalf("offline: %q %v", st.Throttle, err)
	}
	d.Set([2]string{"a", "https://app.test/"}, [2]string{"p", "https://app.test/popup"})
	if now, _ := d.Manager.SessionStatus(st.ID); now.ActiveTarget != "p" || now.Throttle != ThrottleNone {
		t.Fatalf("popup reported throttled: active %q, %q", now.ActiveTarget, now.Throttle)
	}
	if st, err = d.Manager.SetThrottle(st.ID, "slow_3g"); err != nil || st.Throttle != "slow_3g" {
		t.Fatalf("slow_3g on the popup: %q %v", st.Throttle, err)
	}
}
