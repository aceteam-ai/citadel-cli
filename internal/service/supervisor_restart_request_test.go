package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// An outside restart request (citadel-cli#1900) stops the running worker
// gracefully and hands over, even though the interrupted worker exits 0 and has
// been up for less than the restart-code minimum.
func TestSupervisorRestartRequestStopsWorkerAndHandsOver(t *testing.T) {
	// A blocking clock, so the grace timer cannot win against the exit.
	clock := &fakeClock{now: time.Unix(1_000_000, 0), block: true}
	requests := make(chan struct{}, 1)
	child := newFakeChild(0, false)
	child.exitOnInterrupt = true
	starts, handovers := 0, 0
	done := make(chan error, 1)
	go func() {
		done <- RunSupervisor(context.Background(), SupervisorConfig{
			Clock:           clock,
			RestartExitCode: 75,
			RestartRequests: requests,
			Start: func() (SupervisedChild, error) {
				starts++
				if starts > 1 {
					t.Error("relaunched here after a successful handover")
				}
				return child, nil
			},
			Handover: func() bool { handovers++; return true },
		})
	}()
	requests <- struct{}{}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunSupervisor: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not act on the restart request")
	}
	if !child.interrupted || child.killed {
		t.Fatalf("worker interrupted=%v killed=%v, want a graceful stop", child.interrupted, child.killed)
	}
	if handovers != 1 {
		t.Fatalf("handovers = %d, want 1", handovers)
	}
}

// Without a handover (or when it fails) the request relaunches the worker here
// at once, with no backoff.
func TestSupervisorRestartRequestRelaunchesWithoutHandover(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	requests := make(chan struct{}, 1)
	first := newFakeChild(0, false)
	first.exitOnInterrupt = true
	starts := 0
	err := RunSupervisor(context.Background(), SupervisorConfig{
		Clock:           clock,
		RestartRequests: requests,
		Start: func() (SupervisedChild, error) {
			starts++
			if starts == 1 {
				requests <- struct{}{}
				return first, nil
			}
			return newFakeChild(0, true), nil
		},
	})
	if err != nil {
		t.Fatalf("RunSupervisor: %v", err)
	}
	if starts != 2 {
		t.Fatalf("starts = %d, want 2", starts)
	}
	// The only wait is the graceful stop's grace timer, never a backoff.
	for _, d := range clock.sleeps {
		if d != DefaultSupervisorStopGrace {
			t.Fatalf("sleeps = %v, want only the stop grace (no backoff before the relaunch)", clock.sleeps)
		}
	}
}

// A request while waiting out a backoff starts the worker without waiting.
func TestSupervisorRestartRequestEndsBackoff(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0), block: true}
	requests := make(chan struct{}, 1)
	starts := 0
	err := RunSupervisor(context.Background(), SupervisorConfig{
		Clock:           clock,
		RestartRequests: requests,
		Start: func() (SupervisedChild, error) {
			starts++
			if starts == 1 {
				requests <- struct{}{}
				return newFakeChild(1, true), nil
			}
			return newFakeChild(0, true), nil
		},
	})
	if err != nil {
		t.Fatalf("RunSupervisor: %v", err)
	}
	if starts != 2 {
		t.Fatalf("starts = %d, want 2", starts)
	}
}

func TestSupervisorRemoveStaleRestartRequests(t *testing.T) {
	dir := t.TempDir()
	// A margin below now, since file times may be coarser than time.Now.
	before := time.Now().Add(-time.Minute)
	self := SupervisorRestartPath(dir, 42)
	other := SupervisorRestartPath(dir, 7)
	stop := SupervisorStopPath(dir, 7)
	for _, p := range []string{self, other, stop} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := before.Add(-time.Hour)
	if err := os.Chtimes(self, old, old); err != nil {
		t.Fatal(err)
	}
	RemoveStaleRestartRequests(dir, 42, before)
	for _, p := range []string{self, other} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s survived, want removed", filepath.Base(p))
		}
	}
	if _, err := os.Stat(stop); err != nil {
		t.Fatalf("stop request removed by the restart sweep: %v", err)
	}
	fresh := SupervisorRestartPath(dir, 42)
	if err := os.WriteFile(fresh, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	RemoveStaleRestartRequests(dir, 42, before)
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("a request written after the lock was taken was removed: %v", err)
	}
}
