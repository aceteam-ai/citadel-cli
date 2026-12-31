//go:build !windows

package cirunner

import "time"

// UserIdle reports how long the interactive desktop has had no keyboard or
// mouse input. Only Windows desktops are treated as shared, so other
// platforms report no reading.
func UserIdle() (time.Duration, bool) {
	return 0, false
}
