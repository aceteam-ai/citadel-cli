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
			if _, err := a.Execute(context.Background(), job, nil); err != nil {
				t.Fatalf("authorized browser job: %v", err)
			}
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

func TestBrowserJobsIgnoreDesktopPasscode(t *testing.T) {
	for _, jobType := range []string{JobTypeCobrowse, JobTypeCobrowseSession} {
		for _, tc := range []struct {
			name  string
			state func() (jobs.PasscodeState, error)
		}{
			{"configured", passcodeState(true)},
			{"unconfigured", passcodeState(false)},
			{"unwired", nil},
			{"unreadable", func() (jobs.PasscodeState, error) {
				return jobs.PasscodeState{}, errors.New("unreadable passcode state")
			}},
		} {
			t.Run(jobType+"/"+tc.name, func(t *testing.T) {
				for _, payload := range []map[string]any{
					{"action": "status"},
					{"action": "status", "passcode": "wrong"},
				} {
					handler := &recordingDesktopHandler{}
					a := newBrowserLegacyHandlerAdapter(jobType, handler, LegacyHandlerOpts{
						BrowserEnabled:       func() bool { return true },
						DesktopEnabled:       func() bool { return false },
						DesktopPasscodeState: tc.state,
					})
					result, err := a.Execute(context.Background(), &Job{Type: jobType, Payload: payload}, nil)
					if err != nil || result == nil || result.Status != JobStatusSuccess || len(handler.calls()) != 1 {
						t.Fatalf("browser job: result=%+v err=%v calls=%d", result, err, len(handler.calls()))
					}
					if _, present := handler.calls()[0]["passcode"]; present {
						t.Fatal("browser handler received an unused passcode")
					}
				}
			})
		}
	}
}
