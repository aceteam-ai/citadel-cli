package jobs

import (
	"strings"
	"time"
)

// ModelHold is the read-only answer to "is this model currently evicted by a
// job-scoped reservation?" (citadel-cli#2368). Until is the reserving job's
// deadline when it declared one; nil is the normal job-scoped case, where the
// hold ends on Release rather than at a wall-clock time.
type ModelHold struct {
	JobID string
	Until *time.Time
}

// HeldModel reports whether model is currently held down by any reservation
// marker in citadel.yaml. Both managed-service tags and external-unit tags are
// consulted; model matching is exact (models are engine identifiers, not
// display names) and an empty model is never held. A malformed/absent marker
// list means the older marker does not identify a model, so it cannot safely
// claim one: omission never blocks an unrelated model.
func (h *ServiceHandler) HeldModel(model string) (ModelHold, bool, error) {
	manifest, err := h.loadManifest()
	if err != nil {
		return ModelHold{}, false, err
	}
	hold, held := heldModelInManifest(manifest, model)
	return hold, held, nil
}

// HeldModelForTarget is HeldModel for a mesh chat lane (citadel-cli#2368). A
// lane names the PEER its requests go to, so a local reservation marker only
// explains an unavailable model when that peer is this node. A lane pointed at
// another peer must keep forwarding: the local engine being held says nothing
// about the model that peer serves, and answering 503 here would hide the
// peer's real (possibly healthy) response.
//
// selfNames are the node's OTHER mesh names, supplied by the caller (the node
// hostname and stable node id); the manifest's node.name is always considered.
// Matching is case-insensitive, mirroring mesh target resolution.
func (h *ServiceHandler) HeldModelForTarget(target, model string, selfNames ...string) (ModelHold, bool, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return ModelHold{}, false, nil
	}
	manifest, err := h.loadManifest()
	if err != nil {
		return ModelHold{}, false, err
	}
	if !manifest.namesNode(target, selfNames...) {
		return ModelHold{}, false, nil
	}
	hold, held := heldModelInManifest(manifest, model)
	return hold, held, nil
}

// namesNode reports whether target is one of this node's mesh names.
func (m *serviceManifest) namesNode(target string, selfNames ...string) bool {
	if m == nil {
		return false
	}
	candidates := make([]string, 0, len(selfNames)+1)
	candidates = append(candidates, m.Node.Name)
	candidates = append(candidates, selfNames...)
	for _, name := range candidates {
		if name = strings.TrimSpace(name); name != "" && strings.EqualFold(name, target) {
			return true
		}
	}
	return false
}

// heldModelInManifest is the single model-marker lookup shared by HeldModel and
// HeldModelForTarget, so the two can never disagree about what counts as held.
func heldModelInManifest(manifest *serviceManifest, model string) (ModelHold, bool) {
	model = strings.TrimSpace(model)
	if manifest == nil || model == "" {
		return ModelHold{}, false
	}
	for _, svc := range manifest.Services {
		if svc.EvictedByJob == "" || !containsExact(svc.EvictedModels, model) {
			continue
		}
		return ModelHold{JobID: svc.EvictedByJob, Until: parseHoldUntil(svc.EvictedUntil)}, true
	}
	for _, ext := range manifest.EvictableExternalUnits {
		if ext.EvictedByJob == "" || !containsExact(ext.EvictedModels, model) {
			continue
		}
		return ModelHold{JobID: ext.EvictedByJob, Until: parseHoldUntil(ext.EvictedUntil)}, true
	}
	return ModelHold{}, false
}

func containsExact(values []string, want string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == want {
			return true
		}
	}
	return false
}

func parseHoldUntil(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil
	}
	at = at.UTC()
	return &at
}
