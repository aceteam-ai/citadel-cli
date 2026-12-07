package status

import (
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

// Document-parse engine states advertised on the heartbeat.
const (
	// DocumentParseRunning: the engine is up and serving.
	DocumentParseRunning = "running"
	// DocumentParseInstalled: deployed on this node (its compose file is
	// materialized) but not running.
	DocumentParseInstalled = "installed"
)

// DocumentParseEngine is one installed document-parse engine
// (citadel-cli#2298). The set of engines that can appear is the engine
// registry's RoleDocumentParse engines; this lists the ones this node has.
type DocumentParseEngine struct {
	// Engine is the registry name, e.g. "unlimited-ocr".
	Engine string `json:"engine"`
	// Model is the served model id: what the running engine reports, else
	// what it would serve (persisted override or default). Empty when neither
	// resolves.
	Model string `json:"model,omitempty"`
	// Format is the engine's native output format (engine.OutputFormat).
	Format string `json:"format"`
	// Status is DocumentParseRunning or DocumentParseInstalled.
	Status string `json:"status"`
}

// documentParseEngines lists the registry's document-parse engines that are
// running or installed on this node. It reads only what Collect already
// gathered plus the on-disk compose marker, so it adds no probe. Returns nil
// when there are none, keeping the heartbeat field omitted.
func (c *Collector) documentParseEngines(st *NodeStatus) []DocumentParseEngine {
	var out []DocumentParseEngine
	for _, e := range engine.Default().WithRole(engine.RoleDocumentParse) {
		spec := e.Spec()
		entry := DocumentParseEngine{Engine: spec.Name, Format: string(spec.OutputFormat)}
		var svc *ServiceInfo
		for i := range st.Services {
			if st.Services[i].Name == spec.Name {
				svc = &st.Services[i]
				break
			}
		}
		switch {
		case svc != nil && svc.Status == ServiceStatusRunning:
			entry.Status = DocumentParseRunning
			if len(svc.Models) > 0 {
				entry.Model = strings.TrimSpace(svc.Models[0])
			}
		case svc != nil || (c.configDir != "" && c.engineComposeMaterialized(spec.Name)):
			entry.Status = DocumentParseInstalled
		default:
			continue
		}
		if entry.Model == "" && c.configDir != "" {
			entry.Model = c.resolveInstalledModel(spec.Name)
		}
		out = append(out, entry)
	}
	return out
}
