package services

import (
	"reflect"
	"testing"
)

// TestDetectHardwareTarget pins the inference from the existing GOOS + NVIDIA
// probe to the data target: no new probing, and unknown evidence keeps the
// NVIDIA default (the behaviour-preserving "attempt unless absence is proven").
func TestDetectHardwareTarget(t *testing.T) {
	tests := []struct {
		goos    string
		probe   func() int
		want    HardwareTarget
		known   bool
		probeOK bool
	}{
		{goos: "darwin", probe: func() int { t.Fatal("darwin probed NVIDIA"); return 0 }, want: TargetDarwinCPU, known: true},
		{goos: "linux", probe: func() int { return 1 }, want: TargetLinuxNVIDIA, known: true, probeOK: true},
		{goos: "linux", probe: func() int { return 0 }, want: TargetLinuxCPU, known: true, probeOK: true},
		{goos: "linux", probe: func() int { return -1 }, want: TargetLinuxNVIDIA},
		{goos: "linux", probe: nil, want: TargetLinuxNVIDIA},
	}
	for _, tt := range tests {
		got, known := DetectHardwareTarget(tt.goos, tt.probe)
		if got != tt.want || known != tt.known {
			t.Errorf("DetectHardwareTarget(%q) = (%q, %v), want (%q, %v)", tt.goos, got, known, tt.want, tt.known)
		}
	}
}

// TestMissingComposeVariantsNamesKnownEngines pins the doctor-facing report:
// known embedded engines without a usable variant are named (with the explicit
// reason), while operator-defined modules are ignored.
func TestMissingComposeVariantsNamesKnownEngines(t *testing.T) {
	got := MissingComposeVariants(TargetLinuxCPU, []string{"ollama", "vllm", "custom-module", "vllm", "granite-docling"})
	want := []MissingComposeVariant{
		{Engine: "granite-docling", Target: TargetLinuxCPU, Reason: cudaOnlyReason},
		{Engine: "vllm", Target: TargetLinuxCPU, Reason: cudaOnlyReason},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("MissingComposeVariants = %#v, want %#v", got, want)
	}
	if missing := MissingComposeVariants(TargetLinuxNVIDIA, []string{"ollama", "vllm"}); len(missing) != 0 {
		t.Errorf("linux-nvidia unexpectedly reported missing variants: %#v", missing)
	}
}

// TestAddingROCmVariantIsDataOnly is the acceptance fixture for #1367: a ROCm
// llama.cpp target is added by cloning the variant table and adding one data
// entry. No code, build tag or filter map changes, and nothing from this
// fixture ships as an image.
func TestAddingROCmVariantIsDataOnly(t *testing.T) {
	table := make(EngineVariantTable, len(EngineVariants))
	for engine, variants := range EngineVariants {
		clone := make(map[HardwareTarget]ComposeVariant, len(variants)+1)
		for target, variant := range variants {
			clone[target] = variant
		}
		table[engine] = clone
	}
	table["llamacpp"][TargetLinuxROCM] = ComposeVariant{
		ComposeFile: "fixture-rocm-llamacpp.yml",
		Devices:     []string{"/dev/kfd", "/dev/dri"},
		Env:         map[string]string{"HSA_OVERRIDE_GFX_VERSION": "10.3.0"},
	}

	variant, ok := variantFor(table, "llamacpp", TargetLinuxROCM)
	if !ok {
		t.Fatal("llamacpp has no linux-rocm fixture variant")
	}
	if variant.ComposeFile != "fixture-rocm-llamacpp.yml" {
		t.Errorf("rocm compose = %q, want the fixture template", variant.ComposeFile)
	}
	if !reflect.DeepEqual(variant.Devices, []string{"/dev/kfd", "/dev/dri"}) {
		t.Errorf("rocm devices = %v, want /dev/kfd and /dev/dri", variant.Devices)
	}
	if variant.Env["HSA_OVERRIDE_GFX_VERSION"] != "10.3.0" {
		t.Errorf("rocm env = %v, want the fixture HSA override", variant.Env)
	}

	// The production table must not have gained the fixture: adding the entry
	// is the only change a future ROCm PR needs, and this test stays data-only.
	if _, ok := VariantFor("llamacpp", TargetLinuxROCM); ok {
		t.Error("production engine variants unexpectedly contain a linux-rocm entry")
	}
}

// TestBuildServiceMapSelectsHostDefault pins the migration's behaviour: the
// static ServiceMap keeps the Linux base templates on Linux/Windows and swaps
// only ollama/llamacpp for the CPU variants on darwin, exactly as the deleted
// build-tagged embeds did. CUDA-only engines remain materialisable on darwin so
// existing file lookups do not start returning "".
func TestBuildServiceMapSelectsHostDefault(t *testing.T) {
	linux := buildServiceMap("linux")
	darwin := buildServiceMap("darwin")
	if len(linux) != len(EngineVariants) || len(darwin) != len(EngineVariants) {
		t.Fatalf("service map sizes = linux %d, darwin %d, want %d", len(linux), len(darwin), len(EngineVariants))
	}
	if linux["ollama"] != readComposeFile(t, "ollama.yml") {
		t.Error("linux ServiceMap[ollama] must be the NVIDIA template")
	}
	if darwin["ollama"] != readComposeFile(t, "ollama.darwin.yml") {
		t.Error("darwin ServiceMap[ollama] must be the CPU template")
	}
	if linux["llamacpp"] != readComposeFile(t, "llamacpp.yml") {
		t.Error("linux ServiceMap[llamacpp] must be the NVIDIA template")
	}
	if darwin["llamacpp"] != readComposeFile(t, "llamacpp.darwin.yml") {
		t.Error("darwin ServiceMap[llamacpp] must be the CPU template")
	}
	for _, name := range []string{"vllm", "sglang", "bonsai", "diffusers", "unlimited-ocr", "omnivoice", "granite-docling", "llamampere"} {
		if darwin[name] == "" || darwin[name] != linux[name] {
			t.Errorf("darwin ServiceMap[%q] must retain the Linux base for file compatibility", name)
		}
	}
}
