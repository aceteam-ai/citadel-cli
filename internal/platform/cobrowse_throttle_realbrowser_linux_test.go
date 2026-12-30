//go:build linux

package platform

import "testing"

func TestCobrowseRealBrowserThrottle(t *testing.T) {
	runThrottleRealBrowser(t, newRealEnv(t).manager())
}
