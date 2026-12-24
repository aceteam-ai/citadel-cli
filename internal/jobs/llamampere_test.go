package jobs

import (
	"runtime"
	"strings"
	"testing"
)

func TestLlamAmpereStartRefusal(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("managed CUDA engines start on Linux only")
	}
	orig := engineComputeCaps
	t.Cleanup(func() { engineComputeCaps = orig })
	h := NewServiceHandler(t.TempDir())
	h.gpuCount = func() int { return 1 }
	for _, tc := range []struct {
		caps []string
		want string
	}{{[]string{"8.6"}, ""}, {nil, ""}, {[]string{"8.9"}, "compute capability 8.6"}} {
		engineComputeCaps = func() []string { return tc.caps }
		got := h.cudaStartRefusal("llamampere")
		if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("caps %v: refusal = %q, want %q", tc.caps, got, tc.want)
		}
		if got := h.cudaStartRefusal("llamacpp"); got != "" {
			t.Errorf("llamacpp refused: %q", got)
		}
	}
}
