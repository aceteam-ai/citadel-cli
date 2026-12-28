package platform

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// On macOS a stopped podman machine makes every podman call fail; the fallback
// reason names the fix instead of a bare engine error (citadel-cli#1905).
func TestContainerCheckNamesPodmanMachineOnDarwin(t *testing.T) {
	old := containerHostGOOS
	t.Cleanup(func() { containerHostGOOS = old })
	down := func(context.Context, ...string) (string, error) {
		return "", errors.New("info: exit status 125: cannot connect to Podman")
	}
	cases := []struct {
		goos   string
		podman bool
		hint   bool
	}{
		{"darwin", true, true},
		{"darwin", false, false},
		{"linux", true, false},
	}
	for _, c := range cases {
		containerHostGOOS = c.goos
		r := newTestRunner(&fakeEngine{}, c.podman)
		r.eng = down
		err := r.check(false)
		if err == nil || !strings.Contains(err.Error(), "container engine unreachable") {
			t.Fatalf("%s podman=%v: err = %v, want engine unreachable", c.goos, c.podman, err)
		}
		if got := strings.Contains(err.Error(), "podman machine start"); got != c.hint {
			t.Errorf("%s podman=%v: hint present = %v, want %v (%v)", c.goos, c.podman, got, c.hint, err)
		}
	}
}
