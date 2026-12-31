//go:build !windows

package platform

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRevealNeverOpensAFile(t *testing.T) {
	for _, tc := range []struct {
		goos string
		dir  bool
		want string
	}{
		{"darwin", false, "open -R /home/demo/app.json"},
		{"darwin", true, "open -a Finder /home/demo/app.json"},
		{"linux", false, "xdg-open /home/demo"},
		{"linux", true, "xdg-open /home/demo/app.json"},
	} {
		if got := strings.Join(revealCommandFor(tc.goos, "/home/demo/app.json", tc.dir).Args, " "); got != tc.want {
			t.Errorf("%s dir=%t: %q, want %q", tc.goos, tc.dir, got, tc.want)
		}
	}
}

func TestRevealRefusesRelativeAndMissingPaths(t *testing.T) {
	if RevealPath("relative") == nil {
		t.Error("a relative path was accepted")
	}
	if RevealPath(filepath.Join(t.TempDir(), "missing")) == nil {
		t.Error("a missing path was accepted")
	}
}
