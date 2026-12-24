package localmodels

import (
	"strconv"
	"strings"
)

// ParseWindowsNVIDIAProbe chooses the strongest usable GPU from a bounded
// nvidia-smi CSV response. Malformed or unknown rows cannot enable CUDA.
func ParseWindowsNVIDIAProbe(output string, vulkan bool) WindowsGPUProbe {
	chosen := WindowsGPUProbe{VulkanAvailable: vulkan}
	if len(output) > 16*1024 {
		return chosen
	}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Split(strings.TrimSpace(line), ",")
		if len(fields) != 2 && len(fields) != 3 {
			continue
		}
		candidate := WindowsGPUProbe{
			NVIDIADriver:      strings.TrimSpace(fields[0]),
			ComputeCapability: strings.TrimSpace(fields[1]),
			VulkanAvailable:   vulkan,
		}
		if len(fields) == 3 {
			free, err := strconv.ParseUint(strings.TrimSpace(fields[2]), 10, 64)
			if err == nil && free > 0 && free <= 1<<20 {
				candidate.FreeVRAMMiB = free
			}
		}
		switch SelectWindowsEngineVariant(candidate) {
		case "cuda-13.5":
			if SelectWindowsEngineVariant(chosen) != "cuda-13.5" || candidate.FreeVRAMMiB > chosen.FreeVRAMMiB {
				chosen = candidate
			}
		case "cuda-12.4":
			if SelectWindowsEngineVariant(chosen) != "cuda-13.5" &&
				(SelectWindowsEngineVariant(chosen) != "cuda-12.4" || candidate.FreeVRAMMiB > chosen.FreeVRAMMiB) {
				chosen = candidate
			}
		}
	}
	return chosen
}

// WindowsGPUProbe is local hardware information, supplied by the command's
// trusted GPU probe. Empty values mean that the capability was not confirmed.
type WindowsGPUProbe struct {
	NVIDIADriver      string
	ComputeCapability string
	VulkanAvailable   bool
	FreeVRAMMiB       uint64
}

// SelectWindowsEngineVariant chooses the strongest pinned build whose basic
// hardware requirements are confirmed. The install smoke test still verifies
// that the chosen build can actually start on the machine.
func SelectWindowsEngineVariant(probe WindowsGPUProbe) string {
	capability, capOK := dottedVersion(probe.ComputeCapability)
	driver, driverOK := dottedVersion(probe.NVIDIADriver)
	if capOK && driverOK {
		// NVIDIA's CUDA 13.5 release notes assign it driver branch R620.
		// CUDA 13 drops compiled targets below compute capability 7.5.
		if versionAtLeast(driver, [2]int{620, 0}) && versionAtLeast(capability, [2]int{7, 5}) {
			return "cuda-13.5"
		}
		// CUDA 12.4 update 1 lists 551.78 as its Windows driver.
		if versionAtLeast(driver, [2]int{551, 78}) && versionAtLeast(capability, [2]int{5, 0}) {
			return "cuda-12.4"
		}
	}
	if probe.VulkanAvailable {
		return "vulkan"
	}
	return "cpu"
}

func dottedVersion(value string) ([2]int, bool) {
	var result [2]int
	parts := strings.Split(value, ".")
	if len(parts) < 2 {
		return result, false
	}
	for i := range result {
		if parts[i] == "" {
			return result, false
		}
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return result, false
		}
		result[i] = n
	}
	return result, true
}

func versionAtLeast(got, want [2]int) bool {
	return got[0] > want[0] || got[0] == want[0] && got[1] >= want[1]
}
