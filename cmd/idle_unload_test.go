package cmd

import "testing"

// TestManifestIdleUnloadThresholds pins citadel-cli#2884's wiring: only
// services with idle_unload_after get a window, and pinned ones never do.
func TestManifestIdleUnloadThresholds(t *testing.T) {
	if got, errs := manifestIdleUnloadThresholds(nil); got != nil || errs != nil {
		t.Fatalf("nil manifest = %v, %v", got, errs)
	}
	m := &CitadelManifest{
		PinnedServices: []string{"vllm"},
		Services: []Service{
			{Name: "llamacpp", IdleUnloadAfter: "15m"},
			{Name: "vllm", IdleUnloadAfter: "15m"},
			{Name: "ollama"},
			{Name: "bonsai", IdleUnloadAfter: "10"},
		},
	}
	got, errs := manifestIdleUnloadThresholds(m)
	if len(got) != 1 || got["llamacpp"] != 900 {
		t.Fatalf("thresholds = %v", got)
	}
	if len(errs) != 1 {
		t.Fatalf("errs = %v, want one for bonsai", errs)
	}
}
