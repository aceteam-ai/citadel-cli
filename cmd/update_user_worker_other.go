//go:build !windows

package cmd

import "errors"

// processRunsAsCurrentUser is Windows only: elsewhere the per-user worker runs
// under systemd or launchd, and update install never looks for a supervisor.
func processRunsAsCurrentUser(int) (bool, error) {
	return false, errors.New("supervisor owner verification is only available on Windows")
}
