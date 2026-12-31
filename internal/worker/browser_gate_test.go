package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/jobs"
)

func TestBrowserJobsFollowLiveNodeGate(t *testing.T) {
	for _, jobType := range []string{JobTypeCobrowse, JobTypeCobrowseSession} {
		t.Run(jobType, func(t *testing.T) {
			var browser, setup bool
			handler := &recordingDesktopHandler{}
			opts := LegacyHandlerOpts{
				BrowserEnabled:       func() bool { return browser },
				DesktopPasscodeState: passcodeState(true),
				SetupPostureEnabled:  func() bool { return setup },
			}
			a := newBrowserLegacyHandlerAdapter(jobType, handler, opts)
			job := &Job{ID: "browser-gate", Type: jobType, Payload: map[string]any{"action": "status"}}
			if a.CanHandle(jobType) {
				t.Fatal("browser job advertised before local permission")
			}
			if _, err := a.Execute(context.Background(), job, nil); err == nil {
				t.Fatal("browser job ran without local permission")
			}
			if len(handler.calls()) != 0 {
				t.Fatal("disabled browser job reached its handler")
			}

			browser = true
			if !a.CanHandle(jobType) {
				t.Fatal("enabled browser job was not advertised")
			}
			if _, err := a.Execute(context.Background(), job, nil); !isPasscodeRefusal(err) {
				t.Fatalf("browser job without passcode = %v, want refusal", err)
			}
			job.Payload["passcode"] = testNodePasscode
			if _, err := a.Execute(context.Background(), job, nil); err != nil {
				t.Fatalf("authorized browser job: %v", err)
			}
			if _, present := handler.calls()[0]["passcode"]; present {
				t.Fatal("browser handler received the node passcode")
			}
			delete(job.Payload, "passcode")
			browser = false
			if a.CanHandle(jobType) {
				t.Fatal("browser job remained advertised after permission revoke")
			}
			if _, err := a.Execute(context.Background(), job, nil); err == nil || len(handler.calls()) != 1 {
				t.Fatalf("revoked browser job ran: err=%v calls=%d", err, len(handler.calls()))
			}

			setup = true
			if jobType == JobTypeCobrowse {
				if a.CanHandle(jobType) {
					t.Fatal("setup posture admitted the legacy browser")
				}
				return
			}
			if a.CanHandle(jobType) {
				t.Fatal("setup posture overrode Browser revocation")
			}
			browser = true
			if !a.CanHandle(jobType) {
				t.Fatal("setup posture did not admit enabled browser sessions")
			}
			if _, err := a.Execute(context.Background(), job, nil); err != nil {
				t.Fatalf("setup-posture session: %v", err)
			}
		})
	}
}

func isPasscodeRefusal(err error) bool {
	var refusal *jobs.ShellRefusal
	return errors.As(err, &refusal) && refusal.Reason == jobs.ReasonPasscodeInvalid
}

func TestBrowserJobsFailClosedWithoutGateWiring(t *testing.T) {
	handlers := CreateLegacyHandlersWithOpts(LegacyHandlerOpts{})
	for _, jobType := range []string{JobTypeCobrowse, JobTypeCobrowseSession} {
		found := false
		for _, h := range handlers {
			a, ok := h.(*LegacyHandlerAdapter)
			if !ok || a.jobType != jobType {
				continue
			}
			found = true
			if a.CanHandle(jobType) {
				t.Fatalf("%s advertised without a live permission source", jobType)
			}
			if _, err := a.Execute(context.Background(), &Job{ID: "unwired", Type: jobType}, nil); err == nil {
				t.Fatalf("%s ran without a live permission source", jobType)
			}
		}
		if !found {
			t.Fatalf("%s missing from the worker registry", jobType)
		}
	}
}

func TestBrowserJobsRequireConfiguredPasscode(t *testing.T) {
	for _, jobType := range []string{JobTypeCobrowse, JobTypeCobrowseSession} {
		handler := &recordingDesktopHandler{}
		a := newBrowserLegacyHandlerAdapter(jobType, handler, LegacyHandlerOpts{
			BrowserEnabled:       func() bool { return true },
			DesktopPasscodeState: passcodeState(false),
		})
		_, err := a.Execute(context.Background(), &Job{ID: "no-pin", Type: jobType}, nil)
		var refusal *jobs.ShellRefusal
		if !errors.As(err, &refusal) || refusal.Reason != jobs.ReasonPasscodeNotSet {
			t.Fatalf("%s without a configured passcode = %v, want passcode_not_set", jobType, err)
		}
		if len(handler.calls()) != 0 {
			t.Fatalf("%s reached the handler without a passcode", jobType)
		}
	}
}
