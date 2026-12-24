package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/session"
)

// Desktop adapter tests must not depend on the session the test process runs
// in (a Windows CI runner may sit in session 0), so the package default treats
// the console as reachable. Tests that exercise the refusal override it.
func init() {
	desktopReachable = func() (string, string) { return "", "" }
}

func withDesktopReachable(t *testing.T, reason, msg string) {
	t.Helper()
	prev := desktopReachable
	desktopReachable = func() (string, string) { return reason, msg }
	t.Cleanup(func() { desktopReachable = prev })
}

func TestDesktopAdapterRefusesUnreachableConsoleAtOnce(t *testing.T) {
	enabled := func() bool { return true }
	for _, reason := range []string{session.ReasonSession0Isolated, session.ReasonNoInteractiveSession} {
		t.Run(reason, func(t *testing.T) {
			withDesktopReachable(t, reason, "cannot reach the screen")
			handler := &recordingDesktopHandler{}
			a := newDesktopLegacyHandlerAdapter(JobTypeFileScreenshot, handler, enabled, passcodeGate(false))
			result, err := a.Execute(context.Background(), &Job{ID: "s1", Type: JobTypeFileScreenshot, Payload: map[string]any{}}, nil)
			var refusal *jobs.ShellRefusal
			if !errors.As(err, &refusal) || refusal.Reason != reason {
				t.Fatalf("err = %v, want a %s refusal", err, reason)
			}
			if result == nil || result.Status != JobStatusFailure {
				t.Fatalf("result = %+v, want a failure result", result)
			}
			if n := len(handler.calls()); n != 0 {
				t.Fatalf("handler ran %d times, want 0", n)
			}
		})
	}
}

func TestDesktopAdapterPasscodeGateRunsBeforeReachability(t *testing.T) {
	withDesktopReachable(t, session.ReasonSession0Isolated, "cannot reach the screen")
	handler := &recordingDesktopHandler{}
	a := newDesktopLegacyHandlerAdapter(JobTypeVNCType, handler, func() bool { return true }, passcodeGate(true))
	_, err := a.Execute(context.Background(), &Job{ID: "s2", Type: JobTypeVNCType, Payload: map[string]any{"text": "x"}}, nil)
	var refusal *jobs.ShellRefusal
	if !errors.As(err, &refusal) || refusal.Reason != jobs.ReasonPasscodeInvalid {
		t.Fatalf("err = %v, want passcode_invalid before any session verdict", err)
	}
}

func TestDesktopAdapterRunsWhenConsoleReachable(t *testing.T) {
	withDesktopReachable(t, "", "")
	handler := &recordingDesktopHandler{}
	a := newDesktopLegacyHandlerAdapter(JobTypeVNCKeys, handler, func() bool { return true }, passcodeGate(false))
	if _, err := a.Execute(context.Background(), &Job{ID: "s3", Type: JobTypeVNCKeys, Payload: map[string]any{"keys": "a"}}, nil); err != nil {
		t.Fatalf("err = %v, want the handler to run", err)
	}
	if n := len(handler.calls()); n != 1 {
		t.Fatalf("handler ran %d times, want 1", n)
	}
}
