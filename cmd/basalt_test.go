package cmd

import (
	"slices"
	"strings"
	"testing"
)

// citadel-cli#2613: the service choices and the CLI start hold basalt to a
// Blackwell GPU; every other engine is unaffected.
func TestBasaltOfferedAndStartedOnlyOnBlackwell(t *testing.T) {
	original := gpuComputeCapsFn
	t.Cleanup(func() { gpuComputeCapsFn = original })
	writeManifestWithServices(t, nil)
	t.Setenv("PATH", t.TempDir())
	oneGPU := func() int { return 1 }
	for _, tc := range []struct {
		caps    []string
		offered bool
		start   string
	}{
		{[]string{"12.0"}, true, "has no compose_file"}, // past the gate
		{[]string{"8.6"}, false, "compute capability 12.x"},
		{nil, false, "has no compose_file"},
	} {
		gpuComputeCapsFn = func() []string { return tc.caps }
		names := controlCenterAvailableServicesForHost("linux", oneGPU, nil)
		if slices.Contains(names, "basalt") != tc.offered || !slices.Contains(names, "vllm") {
			t.Errorf("caps %v: offered %v", tc.caps, names)
		}
		if err := startService("basalt", "", oneGPU); err == nil || !strings.Contains(err.Error(), tc.start) {
			t.Errorf("caps %v: start error = %v, want %q", tc.caps, err, tc.start)
		}
	}
}
