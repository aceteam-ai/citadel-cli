package compose

import (
	"slices"
	"testing"

	"github.com/aceteam-ai/citadel-cli/services"
)

// TestRequiredLimitControllersIgnoresConditionalMemoryCap pins
// citadel-cli#2171: the embedded engines' memory-cap interpolation is no limit
// unless the manifest sets memory_limit, so it must not make an uncapped start
// require memory delegation on rootless Podman. A literal limit still does.
func TestRequiredLimitControllersIgnoresConditionalMemoryCap(t *testing.T) {
	for _, svc := range services.MemoryLimitServices() {
		got, err := RequiredLimitControllers([]byte(services.ServiceMap[svc]))
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(got, "memory") {
			t.Errorf("%s template requires the memory controller with no manifest cap: %v", svc, got)
		}
	}
	got, err := RequiredLimitControllers([]byte("services:\n  x:\n    mem_limit: 8g\n    pids_limit: 10\n"))
	if err != nil || !slices.Equal(got, []string{"memory", "pids"}) {
		t.Fatalf("literal limits = %v, %v", got, err)
	}
	got, err = RequiredLimitControllers([]byte("services:\n  x:\n    mem_limit: ${SOMETHING_ELSE:-0}\n"))
	if err != nil || !slices.Equal(got, []string{"memory"}) {
		t.Fatalf("a foreign interpolation must still count as a limit: %v, %v", got, err)
	}
}

func TestWithMemoryController(t *testing.T) {
	cases := map[string]struct{ in, want []string }{
		"empty":     {nil, []string{"memory"}},
		"ordered":   {[]string{"cpu", "pids"}, []string{"cpu", "memory", "pids"}},
		"duplicate": {[]string{"memory", "memory"}, []string{"memory"}},
	}
	for name, tc := range cases {
		if got := WithMemoryController(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
