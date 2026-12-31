package status

import "github.com/aceteam-ai/citadel-cli/internal/platform"

// BrowserTag is the capability tag a node advertises while its browser runtime
// is ready (citadel-cli#1766, C8): node-wide browser sessions run in
// containers of the pinned image. It names no queue; it is a placement signal.
const BrowserTag = "browser"

// browserRuntimeFrom projects the platform snapshot onto the heartbeat block.
// Free slots never go negative: a lowered cap can leave more sessions running
// than it now allows.
func browserRuntimeFrom(s platform.BrowserRuntimeStatus) *BrowserRuntime {
	free := s.SlotsTotal - s.SlotsInUse
	if free < 0 {
		free = 0
	}
	return &BrowserRuntime{
		State:       s.State,
		ImageDigest: s.ImageDigest,
		SlotsTotal:  s.SlotsTotal,
		SlotsFree:   free,
	}
}

// withTag returns tags with tag present exactly when on. It never writes into
// the given slice: the collector's capabilities copy shares its Tags backing
// array with the cached capabilities.
func withTag(tags []string, tag string, on bool) []string {
	if hasTag(tags, tag) == on {
		return tags
	}
	out := make([]string, 0, len(tags)+1)
	for _, t := range tags {
		if t != tag {
			out = append(out, t)
		}
	}
	if on {
		out = append(out, tag)
	}
	return out
}

func hasTag(tags []string, tag string) bool {
	for _, t := range tags {
		if t == tag {
			return true
		}
	}
	return false
}
