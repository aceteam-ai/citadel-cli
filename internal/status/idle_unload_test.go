package status

import (
	"testing"
	"time"
)

func TestParseIdleUnloadAfter(t *testing.T) {
	ok := map[string]time.Duration{"": 0, "0": 0, "0s": 0, "15m": 15 * time.Minute, " 1h ": time.Hour, "1m": time.Minute}
	for in, want := range ok {
		got, err := ParseIdleUnloadAfter(in)
		if err != nil || got != want {
			t.Errorf("ParseIdleUnloadAfter(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"15", "-5m", "30s", "soon"} {
		if _, err := ParseIdleUnloadAfter(in); err == nil {
			t.Errorf("ParseIdleUnloadAfter(%q) accepted", in)
		}
	}
}

func TestIdleUnloadThresholdsDropsPinnedOffAndRefused(t *testing.T) {
	got, errs := IdleUnloadThresholds(map[string]string{
		"llamacpp": "15m",
		"vllm":     "10m", // pinned: never unloaded
		"bonsai":   "0",
		"ollama":   "5",
	}, []string{"vllm"})
	if len(got) != 1 || got["llamacpp"] != 900 {
		t.Fatalf("thresholds = %v, want only llamacpp=900", got)
	}
	if len(errs) != 1 {
		t.Fatalf("errs = %v, want one for ollama", errs)
	}
}

// TestIdleUnloadActsWithoutNodeWideGate pins citadel-cli#2884: a service's own
// idle_unload_after unloads it with the env gate off, no other entity is
// touched, and a pinned service is never unloaded.
func TestIdleUnloadActsWithoutNodeWideGate(t *testing.T) {
	var stopped []string
	r := NewAutoStopReconciler(false, 60, func(c IdleCandidate) error {
		stopped = append(stopped, c.Name)
		return nil
	}, nil).WithIdleUnload(map[string]int64{"llamacpp": 900, "pinned": 900})
	if !r.Enabled() {
		t.Fatal("a per-service window must enable the reconciler")
	}
	st := &NodeStatus{
		Services: []ServiceInfo{
			{Name: "llamacpp", Status: ServiceStatusRunning, IdleState: idlePtr(true, 900)},
			{Name: "pinned", Status: ServiceStatusRunning, Pinned: true, IdleState: idlePtr(true, 99999)},
			{Name: "other", Status: ServiceStatusRunning, IdleState: idlePtr(true, 99999)},
		},
		Apps: []AppInfo{{Name: "diffusers", Status: ServiceStatusRunning, IdleState: idlePtr(true, 99999)}},
	}
	if n := r.Reconcile(st); n != 1 || len(stopped) != 1 || stopped[0] != "llamacpp" {
		t.Fatalf("stopped %v (n=%d), want only llamacpp", stopped, n)
	}

	// Below its own window: untouched.
	stopped = nil
	st.Services[0].IdleState = idlePtr(true, 899)
	if n := r.Reconcile(st); n != 0 {
		t.Fatalf("stopped %v below the service's own window", stopped)
	}
}

func TestIdleUnloadOverridesNodeWideThreshold(t *testing.T) {
	var stopped []string
	r := NewAutoStopReconciler(true, 60, func(c IdleCandidate) error {
		stopped = append(stopped, c.Name)
		return nil
	}, nil).WithIdleUnload(map[string]int64{"llamacpp": 900})
	st := &NodeStatus{Services: []ServiceInfo{
		{Name: "llamacpp", Status: ServiceStatusRunning, IdleState: idlePtr(true, 300)},
		{Name: "vllm", Status: ServiceStatusRunning, IdleState: idlePtr(true, 300)},
		{Name: "pinned", Status: ServiceStatusRunning, Pinned: true, IdleState: idlePtr(true, 300)},
	}}
	if n := r.Reconcile(st); n != 1 || stopped[0] != "vllm" {
		t.Fatalf("stopped %v, want only vllm (llamacpp has a longer own window, pinned never)", stopped)
	}
}

func TestWithIdleUnloadIgnoresNonPositive(t *testing.T) {
	r := NewAutoStopReconciler(false, 60, func(IdleCandidate) error { return nil }, nil).
		WithIdleUnload(map[string]int64{"a": 0, "b": -1})
	if r.Enabled() {
		t.Fatal("only non-positive windows must leave the reconciler disabled")
	}
}
