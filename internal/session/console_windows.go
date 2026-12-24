//go:build windows

package session

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var procWTSQuerySessionInformationW = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")

// wtsUserName is WTS_INFO_CLASS WTSUserName.
const wtsUserName = 5

// probeConsole reads this process's session, the active console session and
// the user signed in there. No per-user session helper exists yet, so
// HelperAttached is always false.
func probeConsole() (ConsoleState, bool) {
	st := ConsoleState{ConsoleSession: windows.WTSGetActiveConsoleSessionId()}
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &st.ProcessSession); err != nil {
		// Unknown own session: report it as session 0 so a desktop job is
		// refused rather than left to time out.
		st.ProcessSession = 0
	}
	if st.ConsoleSession != noActiveConsole {
		st.ConsoleUser, st.UserKnown = consoleUserName(st.ConsoleSession)
	}
	return st, true
}

// consoleUserName returns the user name of a session. ok is false when the
// query failed; an empty name with ok true means nobody is signed in there.
func consoleUserName(sessionID uint32) (name string, ok bool) {
	if err := procWTSQuerySessionInformationW.Find(); err != nil {
		return "", false
	}
	var buf *uint16
	var size uint32
	r1, _, _ := procWTSQuerySessionInformationW.Call(
		0, // WTS_CURRENT_SERVER_HANDLE
		uintptr(sessionID),
		wtsUserName,
		uintptr(unsafe.Pointer(&buf)),
		uintptr(unsafe.Pointer(&size)),
	)
	if r1 == 0 || buf == nil {
		return "", false
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(buf)))
	return windows.UTF16PtrToString(buf), true
}
