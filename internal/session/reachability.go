package session

// Typed refusal codes for a desktop job (screenshot, input, VNC) that cannot
// reach an interactive screen from this process. They let the worker fail a
// job at once with the cause instead of letting the capture time out.
const (
	// ReasonNoInteractiveSession means no user is signed in at the console, so
	// there is no screen to capture or drive.
	ReasonNoInteractiveSession = "no_interactive_session"
	// ReasonSession0Isolated means a user may be signed in at the console, but
	// this process runs in a session that cannot reach that desktop (on
	// Windows, the isolated services session 0) and no per-user session helper
	// is attached to carry the job there.
	ReasonSession0Isolated = "session0_isolated"
)

// noActiveConsole is what WTSGetActiveConsoleSessionId returns when no session
// is attached to the physical console.
const noActiveConsole = 0xFFFFFFFF

// ConsoleState is one observation of the Windows console session from this
// process. It is filled by the per-OS probe and judged by the pure
// DesktopRefusal, so the decision is testable on any platform.
type ConsoleState struct {
	// ProcessSession is the session this process runs in.
	ProcessSession uint32
	// ConsoleSession is the active physical console session, or 0xFFFFFFFF
	// when none is attached.
	ConsoleSession uint32
	// UserKnown reports whether the console user query succeeded. When false,
	// ConsoleUser carries no information.
	UserKnown bool
	// ConsoleUser is the user signed in at the console session; empty when the
	// session is at the sign-in screen.
	ConsoleUser string
	// HelperAttached reports whether a per-user session helper for the console
	// session is reachable. No helper exists yet, so the probe reports false.
	HelperAttached bool
}

// DesktopRefusal decides whether a desktop job may run against the console
// screen. It returns ("", "") when it may, otherwise a typed reason and an
// operator-facing message. The rules:
//
//   - The process sits in the active console session: allowed.
//   - Otherwise, a helper for the console session would carry the job: allowed.
//   - No console session, or the console is confirmed to have nobody signed
//     in: no_interactive_session.
//   - Anything else (a user is signed in, or the user could not be read):
//     session0_isolated. An unreadable user never becomes the more specific
//     "nobody is signed in".
func DesktopRefusal(st ConsoleState) (reason, message string) {
	if st.ConsoleSession != noActiveConsole && st.ProcessSession == st.ConsoleSession {
		return "", ""
	}
	if st.HelperAttached && st.ConsoleSession != noActiveConsole {
		return "", ""
	}
	if st.ConsoleSession == noActiveConsole || (st.UserKnown && st.ConsoleUser == "") {
		return ReasonNoInteractiveSession, "no user is signed in at this machine's console, so there is no screen to capture or control"
	}
	if st.ProcessSession == 0 {
		return ReasonSession0Isolated, "the Citadel worker runs in the isolated services session (session 0) and cannot reach the signed-in user's screen; no per-user session helper is attached"
	}
	return ReasonSession0Isolated, "the Citadel worker runs in a session other than the active console session and cannot reach the signed-in user's screen; no per-user session helper is attached"
}

// CheckDesktopReachable probes this process's console state and applies
// DesktopRefusal. It returns ("", "") on platforms without a console session
// model (everything but Windows), leaving their behavior unchanged.
func CheckDesktopReachable() (reason, message string) {
	st, ok := probeConsole()
	if !ok {
		return "", ""
	}
	return DesktopRefusal(st)
}

// applyConsole copies the console observation onto a DesktopInfo for status
// reporting.
func (d *DesktopInfo) applyConsole(st ConsoleState) {
	if st.ConsoleSession != noActiveConsole {
		cs := st.ConsoleSession
		d.ConsoleSession = &cs
	}
	if st.UserKnown {
		d.ConsoleUser = st.ConsoleUser
	}
	helper := st.HelperAttached
	d.SessionHelperAttached = &helper
}
