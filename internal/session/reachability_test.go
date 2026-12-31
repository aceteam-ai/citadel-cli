package session

import "testing"

func TestDesktopRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   ConsoleState
		want string
	}{
		{"worker in the console session", ConsoleState{ProcessSession: 1, ConsoleSession: 1, UserKnown: true, ConsoleUser: "operator"}, ""},
		{"session 0 with a user signed in", ConsoleState{ProcessSession: 0, ConsoleSession: 1, UserKnown: true, ConsoleUser: "operator"}, ReasonSession0Isolated},
		{"session 0 with nobody signed in", ConsoleState{ProcessSession: 0, ConsoleSession: 1, UserKnown: true}, ReasonNoInteractiveSession},
		{"session 0 with no console attached", ConsoleState{ProcessSession: 0, ConsoleSession: noActiveConsole}, ReasonNoInteractiveSession},
		{"session 0 with an unreadable console user", ConsoleState{ProcessSession: 0, ConsoleSession: 1}, ReasonSession0Isolated},
		{"other session than the console", ConsoleState{ProcessSession: 3, ConsoleSession: 1, UserKnown: true, ConsoleUser: "operator"}, ReasonSession0Isolated},
		{"helper attached for the console", ConsoleState{ProcessSession: 0, ConsoleSession: 1, UserKnown: true, ConsoleUser: "operator", HelperAttached: true}, ""},
		{"helper but no console attached", ConsoleState{ProcessSession: 0, ConsoleSession: noActiveConsole, HelperAttached: true}, ReasonNoInteractiveSession},
		{"own session with no console attached", ConsoleState{ProcessSession: noActiveConsole, ConsoleSession: noActiveConsole}, ReasonNoInteractiveSession},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, msg := DesktopRefusal(tc.st)
			if reason != tc.want {
				t.Fatalf("reason = %q, want %q", reason, tc.want)
			}
			if (reason == "") != (msg == "") {
				t.Fatalf("reason %q with message %q: both or neither must be set", reason, msg)
			}
		})
	}
}

func TestApplyConsoleReportsStatusFields(t *testing.T) {
	d := &DesktopInfo{}
	d.applyConsole(ConsoleState{ProcessSession: 0, ConsoleSession: 2, UserKnown: true, ConsoleUser: "operator"})
	if d.ConsoleSession == nil || *d.ConsoleSession != 2 {
		t.Fatalf("ConsoleSession = %v, want 2", d.ConsoleSession)
	}
	if d.ConsoleUser != "operator" {
		t.Fatalf("ConsoleUser = %q", d.ConsoleUser)
	}
	if d.SessionHelperAttached == nil || *d.SessionHelperAttached {
		t.Fatalf("SessionHelperAttached = %v, want false", d.SessionHelperAttached)
	}

	none := &DesktopInfo{}
	none.applyConsole(ConsoleState{ConsoleSession: noActiveConsole})
	if none.ConsoleSession != nil || none.ConsoleUser != "" {
		t.Fatalf("no console: got session %v user %q, want both absent", none.ConsoleSession, none.ConsoleUser)
	}
}
