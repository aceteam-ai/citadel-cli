package jobs

import (
	"strings"
	"testing"
)

// citadel-cli#2613: SERVICE_START and APPLY_DEVICE_CONFIG share this refusal.
func TestBasaltStartRefusedOffBlackwell(t *testing.T) {
	original := gpuComputeCapsFn
	t.Cleanup(func() { gpuComputeCapsFn = original })
	h := &ServiceHandler{gpuCount: func() int { return 1 }}
	for caps, refused := range map[string]bool{"12.0": false, "8.6": true, "": false} {
		gpuComputeCapsFn = func() []string {
			if caps == "" {
				return nil
			}
			return []string{caps}
		}
		got := h.cudaStartRefusal("basalt")
		if (got != "") != refused || (refused && !strings.Contains(got, "12.x")) {
			t.Errorf("caps %q: refusal = %q", caps, got)
		}
		if other := h.cudaStartRefusal("vllm"); other != "" {
			t.Errorf("caps %q: vllm refused: %s", caps, other)
		}
	}
}
