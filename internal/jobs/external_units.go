package jobs

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/status"
)

// externalUnitAction is the boundary for host-managed engine lifecycle:
// systemctl stop/start as the user running citadel. It is a variable only so
// tests can observe the exact action/unit without touching host state. A unit
// the current user is not permitted to manage fails here; Reserve/Release leave
// the durable marker in place so the operator can fix privileges and retry.
var externalUnitAction = func(ctx JobContext, action, unit string) error {
	out, err := exec.CommandContext(ctx.Context(), "systemctl", action, unit).CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("systemctl %s %s: %s", action, unit, detail)
	}
	return nil
}

func runExternalUnitAction(ctx JobContext, action, unit string) error {
	unit = strings.TrimSpace(unit)
	if unit == "" {
		return fmt.Errorf("external unit name is required")
	}
	return externalUnitAction(ctx, action, unit)
}

// externalUnitAllowlist returns the exact host units a reservation may evict.
func externalUnitAllowlist(manifest *serviceManifest) map[string]bool {
	if manifest == nil {
		return nil
	}
	set := make(map[string]bool, len(manifest.EvictableExternalUnits))
	for _, entry := range manifest.EvictableExternalUnits {
		if unit := strings.TrimSpace(entry.Unit); unit != "" {
			set[unit] = true
		}
	}
	return set
}

// reservationUntil records the job's deadline when it has one. A job-scoped
// reservation is normally ended by Release, not a timer, so an absent deadline
// is represented by an empty marker and surfaced as a null "until" to callers.
func reservationUntil(ctx JobContext) string {
	if deadline, ok := ctx.Context().Deadline(); ok {
		return deadline.UTC().Format(time.RFC3339)
	}
	return ""
}

// modelsForService returns the models a running service reported during the
// status collection that preceded its eviction. They are recorded in the
// durable hold so a stopped engine can still answer "which model is held?"
// without probing a server that is intentionally down.
func modelsForService(st *status.NodeStatus, name string) []string {
	if st == nil {
		return nil
	}
	for _, svc := range st.Services {
		if svc.Name == name {
			return append([]string(nil), svc.Models...)
		}
	}
	return nil
}

// externalUnitCandidate is the reservation-relevant view of a running external
// engine: the host unit to stop/start and the models affected by that stop.
type externalUnitCandidate struct {
	Unit   string
	Models []string
}
