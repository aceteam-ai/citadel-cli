package services

import (
	"fmt"
	"strings"
)

// requiredComputeCap lists the engines whose image is built for exactly one
// CUDA compute capability. llamAmpere's kernels are compiled and tuned for
// Ampere (sm_86); other cards keep the stock llamacpp engine
// (aceteam-ai/citadel-cli#2612).
var requiredComputeCap = map[string]string{
	"llamampere": "8.6",
}

// Reasons ComputeCapBlock returns. They are the swap_blocked_reason values the
// heartbeat already uses for bonsai's GPU check.
const (
	ComputeCapUnknown     = "gpu_capability_unknown"
	ComputeCapUnsupported = "gpu_unsupported"
)

// ComputeCapBlock reports why name must not be offered on a node whose GPUs
// have the given compute capabilities, or "" when it may be. The compose file
// reserves every GPU, so every GPU must match; no reading at all is unknown,
// which blocks too. An engine with no entry in requiredComputeCap never blocks.
func ComputeCapBlock(name string, caps []string) string {
	want, gated := requiredComputeCap[name]
	if !gated {
		return ""
	}
	if len(caps) == 0 {
		return ComputeCapUnknown
	}
	for _, c := range caps {
		if c != want {
			return ComputeCapUnsupported
		}
	}
	return ""
}

// FilterByComputeCap drops the names ComputeCapBlock refuses, keeping order.
// caps is called at most once, and only when a gated engine is in names.
func FilterByComputeCap(names []string, caps func() []string) []string {
	var read []string
	sampled := false
	out := make([]string, 0, len(names))
	for _, name := range names {
		if _, gated := requiredComputeCap[name]; gated {
			if !sampled {
				read, sampled = caps(), true
			}
			if ComputeCapBlock(name, read) != "" {
				continue
			}
		}
		out = append(out, name)
	}
	return out
}

// ComputeCapStartRefusal is the start-path half. Like CUDAStartRefusal it
// refuses only on positive evidence (a GPU known to have another capability):
// a failed probe keeps the normal attempt for an operator who asked for it.
func ComputeCapStartRefusal(name string, caps func() []string) string {
	want, gated := requiredComputeCap[name]
	if !gated {
		return ""
	}
	read := caps()
	if ComputeCapBlock(name, read) != ComputeCapUnsupported {
		return ""
	}
	return fmt.Sprintf("%s requires NVIDIA GPUs with compute capability %s (found %s), not starting", name, want, strings.Join(read, ", "))
}
