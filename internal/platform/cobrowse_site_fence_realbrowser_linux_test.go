//go:build linux

package platform

import "testing"

// TestCobrowseRealBrowserSiteFence runs the shared expected_site scenario
// against the real Linux runner. The name matches the CI job's run list.
func TestCobrowseRealBrowserSiteFence(t *testing.T) {
	e := newRealEnv(t)
	runSiteFenceRealBrowser(t, e.manager())
}
