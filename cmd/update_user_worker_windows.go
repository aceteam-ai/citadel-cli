//go:build windows

package cmd

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// processRunsAsCurrentUser compares the token user of process pid with this
// process's. A process another account owns usually cannot be opened at all,
// which is an error: an unreadable owner is never treated as ours.
func processRunsAsCurrentUser(pid int) (bool, error) {
	if pid <= 0 {
		return false, fmt.Errorf("invalid PID %d", pid)
	}
	self, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false, fmt.Errorf("read this process's user: %w", err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false, fmt.Errorf("open process: %w", err)
	}
	defer windows.CloseHandle(h)
	var tok windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &tok); err != nil {
		return false, fmt.Errorf("open process token: %w", err)
	}
	defer tok.Close()
	user, err := tok.GetTokenUser()
	if err != nil {
		return false, fmt.Errorf("read process user: %w", err)
	}
	return windows.EqualSid(user.User.Sid, self.User.Sid), nil
}
