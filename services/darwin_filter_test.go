package services

import "testing"

// TestAvailableServicesFor_DarwinFiltersCUDAEngines pins that darwin advertises
// only engines with a usable darwin-cpu variant and never a CUDA-only engine
// (citadel-cli#1042, now data-driven by EngineVariants in #1367).
func TestAvailableServicesFor_DarwinFiltersCUDAEngines(t *testing.T) {
	darwin := availableServicesFor("darwin")
	inDarwin := make(map[string]bool, len(darwin))
	for _, s := range darwin {
		inDarwin[s] = true
	}

	// ollama/llamacpp have darwin CPU/arm64 compose variants; the utility
	// services carry no GPU reservation, including CPU-only sanotts.
	mustInclude := []string{"ollama", "llamacpp", "transcribe", "kokoro", "tei", "extraction", "sanotts"}
	for _, s := range mustInclude {
		if !inDarwin[s] {
			t.Errorf("darwin available services missing %q; got %v", s, darwin)
		}
	}

	// CUDA-only engines are never advertised on darwin.
	mustExclude := []string{"vllm", "sglang", "bonsai", "diffusers", "unlimited-ocr", "omnivoice", "granite-docling", "basalt"}
	for _, s := range mustExclude {
		if inDarwin[s] {
			t.Errorf("darwin available services must NOT advertise CUDA-only engine %q; got %v", s, darwin)
		}
	}
}

// TestAvailableServicesFor_NonDarwinIsFullMap pins that every non-darwin OS gets
// the complete ServiceMap (no filtering), so linux/windows behavior is unchanged.
func TestAvailableServicesFor_NonDarwinIsFullMap(t *testing.T) {
	for _, goos := range []string{"linux", "windows"} {
		got := availableServicesFor(goos)
		if len(got) != len(ServiceMap) {
			t.Errorf("availableServicesFor(%q) returned %d services, want all %d", goos, len(got), len(ServiceMap))
		}
	}
}

// TestServiceMapDarwinClassificationExhaustive is the table test from
// citadel-cli#1367: every ServiceMap engine must carry an explicit entry for
// every supported hardware target, either a usable ComposeFile or an
// Unsupported marker with a Reason. There are no implicit gaps.
func TestServiceMapDarwinClassificationExhaustive(t *testing.T) {
	for name := range ServiceMap {
		variants, ok := EngineVariants[name]
		if !ok {
			t.Errorf("engine %q is in ServiceMap but has no EngineVariants entry", name)
			continue
		}
		for _, target := range SupportedHardwareTargets {
			v, ok := variants[target]
			if !ok {
				t.Errorf("engine %q does not classify target %q; add a supported or explicit unsupported entry", name, target)
				continue
			}
			switch {
			case v.Unsupported && v.ComposeFile != "":
				t.Errorf("engine %q target %q is marked unsupported but still carries a compose template", name, target)
			case v.Unsupported && v.Reason == "":
				t.Errorf("engine %q target %q is marked unsupported without a reason", name, target)
			case !v.Unsupported && v.ComposeFile == "":
				t.Errorf("engine %q target %q is supported but has no compose template", name, target)
			}
		}
	}

	// And the reverse: the variant table may not name an engine that is not in
	// ServiceMap.
	for name := range EngineVariants {
		if _, ok := ServiceMap[name]; !ok {
			t.Errorf("EngineVariants names %q which is not in ServiceMap", name)
		}
	}
}
