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
	model = strings.TrimSpace(model)
	if model == "" {
		return ModelHold{}, false, nil
	}
	manifest, err := h.loadManifest()
	if err != nil {
		return ModelHold{}, false, err
	}
	for _, svc := range manifest.Services {
		if svc.EvictedByJob == "" || !containsExact(svc.EvictedModels, model) {
			continue
		}
		return ModelHold{JobID: svc.EvictedByJob, Until: parseHoldUntil(svc.EvictedUntil)}, true, nil
	}
	for _, ext := range manifest.EvictableExternalUnits {
		if ext.EvictedByJob == "" || !containsExact(ext.EvictedModels, model) {
			continue
		}
		return ModelHold{JobID: ext.EvictedByJob, Until: parseHoldUntil(ext.EvictedUntil)}, true, nil
	}
	return ModelHold{}, false, nil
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
