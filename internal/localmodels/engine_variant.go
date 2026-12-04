package localmodels

import (
	"strconv"
	"strings"
)

// WindowsGPUProbe is local hardware information, supplied by the command's
// trusted GPU probe. Empty values mean that the capability was not confirmed.
type WindowsGPUProbe struct {
	NVIDIADriver      string
	ComputeCapability string
	VulkanAvailable   bool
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
