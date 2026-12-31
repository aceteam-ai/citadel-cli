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

// computeCapRule is the compute capability an engine's build targets.
type computeCapRule struct {
	major int
	minor int // anyMinor accepts the whole major version
	// everyGPU holds each GPU to the rule, for an engine whose compose file uses
	// them all. Otherwise only the first counts: it is the one the engine runs
	// on by default, so a matching second card does not help.
	everyGPU bool
}

const anyMinor = -1

// engineComputeCap maps an engine to its requirement. An engine absent here has
// none.
var engineComputeCap = map[string]computeCapRule{
	// Blackwell: 12.0 (x64 build) and 12.1 (arm64 build).
	"basalt": {major: 12, minor: anyMinor},
	// Kernels compiled and tuned for Ampere sm_86; other cards keep the stock
	// llamacpp engine (citadel-cli#2612).
	"llamampere": {major: 8, minor: 6, everyGPU: true},
}

func (r computeCapRule) String() string {
	if r.minor == anyMinor {
		return fmt.Sprintf("%d.x", r.major)
	}
	return fmt.Sprintf("%d.%d", r.major, r.minor)
}

// judge compares one GPU's capability, as nvidia-smi prints it, to the rule.
func (r computeCapRule) judge(capability string) ComputeCapFit {
	majorText, minorText, _ := strings.Cut(capability, ".")
	major, majorErr := strconv.Atoi(majorText)
	minor, minorErr := strconv.Atoi(minorText)
	if majorErr != nil || minorErr != nil {
		return ComputeCapUnknown
	}
	if major != r.major || (r.minor != anyMinor && minor != r.minor) {
		return ComputeCapUnsupported
	}
	return ComputeCapOK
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
// nvidia-smi order. A GPU known not to match outweighs one that could not be
// read. caps is called only for an engine that has a requirement.
func ComputeCapFitFor(name string, caps func() []string) ComputeCapFit {
	rule, required := engineComputeCap[name]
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
	if !rule.everyGPU {
		list = list[:1]
	}
	fit := ComputeCapOK
	for _, capability := range list {
		switch rule.judge(capability) {
		case ComputeCapUnsupported:
			return ComputeCapUnsupported
		case ComputeCapUnknown:
			fit = ComputeCapUnknown
		}
	}
	return fit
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
	rule := engineComputeCap[name]
	which := "as the first GPU"
	if rule.everyGPU {
		which = "on every GPU"
	}
	return fmt.Sprintf("%s requires NVIDIA compute capability %s %s, not starting", name, rule, which)
}
