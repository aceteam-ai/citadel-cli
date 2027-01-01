package status

import "testing"

func TestEngineGPUBlockReason(t *testing.T) {
	cases := []struct {
		name string
		caps []string
		want string
	}{
		{"unknown", nil, "gpu_capability_unknown"},
		{"malformed", []string{"unknown"}, "gpu_capability_unknown"},
		{"turing", []string{"7.5"}, "gpu_unsupported"},
		{"ampere-low", []string{"8.0"}, "gpu_unsupported"},
		{"ampere-supported", []string{"8.6"}, ""},
		{"ada", []string{"8.9"}, ""},
		{"minor-ten", []string{"8.10"}, ""},
		{"next-major", []string{"9.0"}, ""},
		{"mixed-devices", []string{"8.6", "7.5"}, "gpu_unsupported"},
		{"unresolved-device", []string{"8.6", "unknown"}, "gpu_capability_unknown"},
		{"unsupported-after-unknown", []string{"unknown", "7.5"}, "gpu_unsupported"},
		{"unknown-after-unsupported", []string{"7.5", "unknown"}, "gpu_unsupported"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := engineGPUComputeCapsFn
			engineGPUComputeCapsFn = func() []string { return tc.caps }
			t.Cleanup(func() { engineGPUComputeCapsFn = original })
			if got := engineGPUBlockReason("bonsai"); got != tc.want {
				t.Fatalf("Bonsai GPU block reason = %q, want %q", got, tc.want)
			}
			if got := engineGPUBlockReason("vllm"); got != "" {
				t.Fatalf("unrestricted engine GPU block reason = %q", got)
			}
			// llamampere runs on 8.6 only, so a newer card is refused too.
			if got := engineGPUBlockReason("llamampere"); (got == "") != (tc.name == "ampere-supported") {
				t.Fatalf("llamampere GPU block reason = %q", got)
			}
		})
	}
}

func TestBonsaiGPUPreflightAgreesWithHeartbeat(t *testing.T) {
	stubHotswapPreflightPass(t)
	dir := t.TempDir()
	writeInstalledEngine(t, dir, "bonsai", "")
	collector := NewCollector(CollectorConfig{ConfigDir: dir, ModelHotswap: true})
	for _, tc := range []struct {
		name string
		caps []string
		want string
	}{
		{"unsupported", []string{"7.5"}, "gpu_unsupported"},
		{"unknown", nil, "gpu_capability_unknown"},
		{"supported", []string{"8.6"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engineGPUComputeCapsFn = func() []string { return tc.caps }
			engines := collector.collectInstalledEngines(map[string]struct{}{}, map[string]struct{}{}, SystemMetrics{})
			if len(engines) != 1 || engines[0].Name != "bonsai" {
				t.Fatalf("installed engines = %+v, want Bonsai", engines)
			}
			if engines[0].SwapBlocked != (tc.want != "") || engines[0].SwapBlockedReason != tc.want {
				t.Fatalf("heartbeat block = (%v, %q), want %q", engines[0].SwapBlocked, engines[0].SwapBlockedReason, tc.want)
			}
			if tc.want != "" && engines[0].VRAMEstimateMB != 0 {
				t.Fatalf("blocked engine has VRAM estimate %d", engines[0].VRAMEstimateMB)
			}
			blocked, reason := EngineServeablePreflight(dir, "bonsai", SystemMetrics{})
			if blocked != (tc.want != "") || reason != tc.want {
				t.Fatalf("request preflight = (%v, %q), want %q", blocked, reason, tc.want)
			}
		})
	}
}
