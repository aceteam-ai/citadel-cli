package status

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"testing"
)

// No test in this package queries this machine's GPU for its capability.
func init() { engineGPUComputeCapsFn = func() []string { return nil } }

func setComputeCaps(t *testing.T, caps ...string) {
	t.Helper()
	original := engineGPUComputeCapsFn
	engineGPUComputeCapsFn = func() []string { return caps }
	t.Cleanup(func() { engineGPUComputeCapsFn = original })
}

// citadel-cli#2613: the heartbeat offers basalt only on compute capability 12.x.
func TestBasaltAdvertisedOnlyOnBlackwell(t *testing.T) {
	for _, tc := range []struct {
		caps  []string
		want  bool
		block string
	}{
		{[]string{"12.0"}, true, ""},
		{[]string{"8.9"}, false, "gpu_unsupported"},
		{nil, false, "gpu_capability_unknown"},
	} {
		setComputeCaps(t, tc.caps...)
		var caps NodeCapabilities
		populateServices(&caps, "linux", func() int { return 1 })
		if got := slices.Contains(caps.AvailableServices, "basalt"); got != tc.want {
			t.Errorf("caps %v: advertised = %v, want %v", tc.caps, got, tc.want)
		}
		if !slices.Contains(caps.AvailableServices, "vllm") {
			t.Errorf("caps %v: vllm withheld", tc.caps)
		}
		if got := engineGPUBlockReason("basalt"); got != tc.block {
			t.Errorf("caps %v: swap block = %q, want %q", tc.caps, got, tc.block)
		}
	}
}

// Basalt lists its model while the weights still load, so a listed model must
// not count as servable until /health says so.
func TestDiscoverModelsBasaltWaitsForHealth(t *testing.T) {
	health := http.StatusServiceUnavailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(health)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"Qwen4-35B-A3B-NVFP4.basalt"}]}`))
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	m := NewModelDiscovery()
	m.host = u.Hostname()
	if models, err := m.DiscoverModels(context.Background(), "basalt", port); err == nil {
		t.Fatalf("loading engine reported %v", models)
	}
	health = http.StatusOK
	models, err := m.DiscoverModels(context.Background(), "basalt", port)
	if err != nil || len(models) != 1 || models[0] != "Qwen4-35B-A3B-NVFP4.basalt" {
		t.Fatalf("models = %v, %v", models, err)
	}
}
