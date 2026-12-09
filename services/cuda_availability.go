package services

import (
	"fmt"
	"slices"
)

// CUDAStartRefusal skips only a positively GPU-less Linux host running an
// engine whose linux-cpu variant is explicitly unsupported. Unknown, including
// a failed driver probe on NVIDIA hardware, keeps the normal attempt. Custom /
// operator-defined services are not in the embedded variant table and are never
// refused here.
func CUDAStartRefusal(name, goos string, gpuCount func() int) string {
	if goos != "linux" {
		return ""
	}
	if _, embedded := EngineVariants[name]; !embedded {
		return ""
	}
	if VariantSupported(name, TargetLinuxCPU) {
		return ""
	}
	if gpuCount == nil || gpuCount() != 0 {
		return ""
	}
	return fmt.Sprintf("%s requires an NVIDIA GPU, not starting", name)
}

// AvailableServicesForHost applies live hardware policy to the OS build list.
// GetAvailableServices remains the static build inventory used by CLI help;
// heartbeats and interactive deployment choices use this host-specific list.
// A currently serving vLLM remains available through external-engine adoption;
// serving names must come from a live observation, never cached configuration.
func AvailableServicesForHost(goos string, gpuCount func() int, serving ...string) []string {
	keys := availableServicesFor(goos)
	if goos != "linux" || gpuCount == nil || gpuCount() != 0 {
		return keys
	}
	filtered := make([]string, 0, len(keys))
	for _, name := range keys {
		if VariantSupported(name, TargetLinuxCPU) || (name == "vllm" && slices.Contains(serving, name)) {
			filtered = append(filtered, name)
		}
	}
	return filtered
}
