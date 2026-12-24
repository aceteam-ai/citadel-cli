// services/compute_cap.go
//
// Engines whose binaries are built for one CUDA compute-capability generation
// (citadel-cli#2613). An NVIDIA GPU being present is not enough for them, so
// they are advertised only on a matching card. Callers supply the capabilities
// (platform.GPUComputeCapsCached); this package runs no probe.
package services

import (
	"fmt"
	"strconv"
	"strings"
)

// engineComputeCapMajor maps an engine to the compute-capability major version
// its build targets. An engine absent here has no such requirement.
var engineComputeCapMajor = map[string]int{
	"basalt": 12, // Blackwell: 12.0 (x64 build) and 12.1 (arm64 build)
}

// ComputeCapFit is what a node's compute capabilities say about an engine.
type ComputeCapFit int

const (
	// ComputeCapOK: the engine has no requirement, or the GPU meets it.
	ComputeCapOK ComputeCapFit = iota
	// ComputeCapUnknown: the capability could not be read.
	ComputeCapUnknown
	// ComputeCapUnsupported: the GPU is known not to meet the requirement.
	ComputeCapUnsupported
)

// ComputeCapFitFor judges name against caps, the node's compute capabilities in
// nvidia-smi order. Only the first GPU counts: it is the one such an engine
// runs on by default, so a matching second card does not help. caps is called
// only for an engine that has a requirement.
func ComputeCapFitFor(name string, caps func() []string) ComputeCapFit {
	want, required := engineComputeCapMajor[name]
	if !required {
		return ComputeCapOK
	}
	if caps == nil {
		return ComputeCapUnknown
	}
	list := caps()
	if len(list) == 0 {
		return ComputeCapUnknown
	}
	major, minor, ok := strings.Cut(list[0], ".")
	got, err := strconv.Atoi(major)
	if _, minorErr := strconv.Atoi(minor); !ok || err != nil || minorErr != nil {
		return ComputeCapUnknown
	}
	if got != want {
		return ComputeCapUnsupported
	}
	return ComputeCapOK
}

// FilterByComputeCap drops the engines the node's GPU is not known to support.
// Unknown evidence withholds them: such an engine is offered only on a card
// that is positively a match.
func FilterByComputeCap(names []string, caps func() []string) []string {
	kept := make([]string, 0, len(names))
	for _, name := range names {
		if ComputeCapFitFor(name, caps) == ComputeCapOK {
			kept = append(kept, name)
		}
	}
	return kept
}

// ComputeCapStartRefusal explains why name must not start on this GPU, or
// returns "". Like CUDAStartRefusal, a failed probe keeps the normal attempt.
func ComputeCapStartRefusal(name string, caps func() []string) string {
	if ComputeCapFitFor(name, caps) != ComputeCapUnsupported {
		return ""
	}
	return fmt.Sprintf("%s requires an NVIDIA GPU with compute capability %d.x as the first GPU, not starting",
		name, engineComputeCapMajor[name])
}
