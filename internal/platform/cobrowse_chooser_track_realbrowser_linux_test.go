//go:build linux

package platform

import "testing"

// TestCobrowseRealBrowserTrackedChooser runs the shared tracked-chooser
// scenario against the real Linux runner (citadel-cli#1738 S3). Opt-in like
// the other real-browser tests; the name matches the CI job's
// ^TestCobrowseRealBrowser list.
func TestCobrowseRealBrowserTrackedChooser(t *testing.T) {
	e := newRealEnv(t)
	runTrackedChooserWatcherRealBrowser(t, e.manager())
}
