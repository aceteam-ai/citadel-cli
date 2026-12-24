package platform

import (
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// Each OS states its own browser and display requirements (citadel-cli#1548).
// The list is static, so all three are checked on any CI host.
func TestCobrowseRequirementsPerOS(t *testing.T) {
	min := strconv.Itoa(MinHeadlessBrowserMajor)
	cases := []struct {
		goos      string
		mustHave  []string
		mustLack  []string
		wantCount int
	}{
		{"windows", []string{"Windows 10 or 11", "Microsoft Edge", "Google Chrome", min, "policy"}, []string{"Xvfb", "/Applications"}, 3},
		{"darwin", []string{"Google Chrome", "Microsoft Edge", "Chromium", "/Applications", min, "~/Library/Caches/Citadel"}, []string{"Xvfb", "Windows"}, 2},
		{"linux", []string{"google-chrome", "chromium", "Xvfb", EnvCobrowseDisplay}, []string{"Edge", "/Applications"}, 2},
	}
	for _, c := range cases {
		t.Run(c.goos, func(t *testing.T) {
			reqs := cobrowseRequirementsFor(c.goos)
			if len(reqs) != c.wantCount {
				t.Fatalf("%d requirements, want %d: %q", len(reqs), c.wantCount, reqs)
			}
			all := strings.Join(reqs, "\n")
			for _, s := range c.mustHave {
				if !strings.Contains(all, s) {
					t.Errorf("missing %q in %q", s, reqs)
				}
			}
			for _, s := range c.mustLack {
				if strings.Contains(all, s) {
					t.Errorf("unexpected %q in %q", s, reqs)
				}
			}
		})
	}
}

// The reported block names this OS and its host runner.
func TestCobrowseHostInfoMatchesThisOS(t *testing.T) {
	h := CobrowseHostInfo()
	if h.OS != runtime.GOOS {
		t.Errorf("OS = %q, want %q", h.OS, runtime.GOOS)
	}
	if h.Runner != newDefaultBrowserRunner().Name() {
		t.Errorf("Runner = %q, want the host runner %q", h.Runner, newDefaultBrowserRunner().Name())
	}
	if strings.Join(h.Requirements, "\n") != strings.Join(cobrowseRequirementsFor(runtime.GOOS), "\n") {
		t.Errorf("Requirements = %q", h.Requirements)
	}
}
