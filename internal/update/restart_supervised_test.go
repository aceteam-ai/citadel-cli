package update

import "testing"

// TestSupervisedRestartIsAStaticFlag pins that the Windows restart decision
// comes from the supervisor flag alone, never from a probe that could fail and
// turn the restart into an unsupervised spawned copy.
func TestSupervisedRestartIsAStaticFlag(t *testing.T) {
	t.Cleanup(func() { SetSupervisedRestart(false) })
	if restartBySupervisor() {
		t.Fatal("supervised restart on by default")
	}
	SetSupervisedRestart(true)
	if !restartBySupervisor() {
		t.Fatal("supervised restart not honoured")
	}
	SetSupervisedRestart(false)
	if restartBySupervisor() {
		t.Fatal("supervised restart not cleared")
	}
}

// TestWindowsRestartNeverSpawnsUnderASupervisor pins that a worker run by the
// Windows Service Control Manager or the per-user supervisor exits for its
// supervisor and never spawns a detached copy outside it (citadel-cli#1579).
func TestWindowsRestartNeverSpawnsUnderASupervisor(t *testing.T) {
	cases := []struct {
		supervised, scm bool
		want            restartAction
	}{
		{false, false, restartSpawn},
		{true, false, restartExitForSupervisor},
		{false, true, restartExitForService},
		{true, true, restartExitForService},
	}
	for _, c := range cases {
		if got := windowsRestartAction(c.supervised, c.scm); got != c.want {
			t.Errorf("supervised=%v scm=%v: got %v, want %v", c.supervised, c.scm, got, c.want)
		}
	}
	if ServiceRestartExitCode == 0 {
		t.Fatal("service restart must exit non-zero so the SCM counts it as a failure")
	}
}

func TestServiceControlManagedFlag(t *testing.T) {
	t.Cleanup(func() { SetServiceControlManaged(false) })
	if ServiceControlManaged() {
		t.Fatal("service-managed on by default")
	}
	SetServiceControlManaged(true)
	if !ServiceControlManaged() {
		t.Fatal("service-managed not honoured")
	}
}
