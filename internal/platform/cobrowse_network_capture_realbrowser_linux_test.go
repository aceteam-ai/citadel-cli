//go:build linux

package platform

import "testing"

func TestCobrowseRealBrowserNetworkCapture(t *testing.T) {
	runNetworkCaptureRealBrowser(t, newRealEnv(t).manager())
}
