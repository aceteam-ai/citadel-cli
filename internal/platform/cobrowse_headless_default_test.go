//go:build windows || darwin

package platform

import "testing"

func TestHeadlessDefaultDesktopViewport(t *testing.T) {
	if defaultHeadlessWindowSize != "1440,900" {
		t.Fatalf("default headless viewport = %q", defaultHeadlessWindowSize)
	}
	args := buildChromeArgs(cobrowseLaunchOptions{headless: true, windowSize: defaultHeadlessWindowSize})
	if !containsArg(args, "--window-size=1440,900") {
		t.Fatalf("headless launch omitted desktop viewport: %v", args)
	}
}
