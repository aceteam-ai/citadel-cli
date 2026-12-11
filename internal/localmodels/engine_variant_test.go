package localmodels

import "testing"

func TestSelectWindowsEngineVariant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		probe   WindowsGPUProbe
		variant string
	}{
		{name: "current NVIDIA", probe: WindowsGPUProbe{NVIDIADriver: "621.01", ComputeCapability: "8.6", VulkanAvailable: true}, variant: "cuda-13.5"},
		{name: "CUDA 13 driver boundary", probe: WindowsGPUProbe{NVIDIADriver: "620.00", ComputeCapability: "7.5"}, variant: "cuda-13.5"},
		{name: "older driver", probe: WindowsGPUProbe{NVIDIADriver: "580.01", ComputeCapability: "8.6"}, variant: "cuda-12.4"},
		{name: "CUDA 12 driver boundary", probe: WindowsGPUProbe{NVIDIADriver: "551.78", ComputeCapability: "6.1"}, variant: "cuda-12.4"},
		{name: "CUDA 13 excludes older GPU", probe: WindowsGPUProbe{NVIDIADriver: "621.01", ComputeCapability: "6.1"}, variant: "cuda-12.4"},
		{name: "Vulkan fallback", probe: WindowsGPUProbe{NVIDIADriver: "551.77", ComputeCapability: "8.6", VulkanAvailable: true}, variant: "vulkan"},
		{name: "unconfirmed GPU", probe: WindowsGPUProbe{NVIDIADriver: "unknown", ComputeCapability: "8.6"}, variant: "cpu"},
		{name: "no GPU", variant: "cpu"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SelectWindowsEngineVariant(tc.probe); got != tc.variant {
				t.Fatalf("SelectWindowsEngineVariant() = %q, want %q", got, tc.variant)
			}
		})
	}
}

func TestParseWindowsNVIDIAProbe(t *testing.T) {
	probe := ParseWindowsNVIDIAProbe("invalid\n551.78, 6.1\n621.01, 8.6\n", false)
	if got := SelectWindowsEngineVariant(probe); got != "cuda-13.5" {
		t.Fatalf("variant = %s, want cuda-13.5", got)
	}
	if got := SelectWindowsEngineVariant(ParseWindowsNVIDIAProbe("N/A, N/A\n", true)); got != "vulkan" {
		t.Fatalf("unknown NVIDIA row variant = %s, want vulkan", got)
	}
	probe = ParseWindowsNVIDIAProbe("621.01, 8.6, 8192\n621.01, 8.6, 20480\n621.01, 8.6, N/A\n", false)
	if probe.FreeVRAMMiB != 20480 {
		t.Fatalf("chosen free VRAM = %d MiB, want 20480", probe.FreeVRAMMiB)
	}
	if got := SelectWindowsEngineVariant(ParseWindowsNVIDIAProbe("621.01, 8.6, N/A\n", false)); got != "cuda-13.5" {
		t.Fatalf("missing memory reading changed install variant to %q", got)
	}
}
