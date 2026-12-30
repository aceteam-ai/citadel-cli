package cmd

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// An intentional restart clears the unit's restart counter BEFORE exiting, so
// systemd's RestartSteps backoff does not apply to it (citadel-cli#1557).
func TestExitForIntentionalRestartResetsCounterBeforeExit(t *testing.T) {
	var calls []string
	origExit, origReset := processExiter, resetOwnRestartCounter
	defer func() { processExiter, resetOwnRestartCounter = origExit, origReset }()
	resetOwnRestartCounter = func(context.Context) error { calls = append(calls, "reset"); return nil }
	processExiter = func(code int) {
		if code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
		calls = append(calls, "exit")
	}

	exitForIntentionalRestart(1)

	if want := []string{"reset", "exit"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// A failed reset never blocks the restart: the node still comes back, only
// with the older backoff.
func TestExitForIntentionalRestartExitsWhenResetFails(t *testing.T) {
	exited := false
	origExit, origReset := processExiter, resetOwnRestartCounter
	defer func() { processExiter, resetOwnRestartCounter = origExit, origReset }()
	resetOwnRestartCounter = func(context.Context) error { return errors.New("systemctl failed") }
	processExiter = func(int) { exited = true }

	exitForIntentionalRestart(1)

	if !exited {
		t.Fatal("restart did not exit after a failed counter reset")
	}
}
