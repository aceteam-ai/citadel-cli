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
	// Default marks the engine the node routes a request to when the request
	// names none (config.DocumentParse.Default), so the platform can tell which
	// parser an unspecific request will reach. At most one entry carries it, and
	// only when that engine is installed.
	Default bool `json:"default,omitempty"`
	// DefaultModel is the model the node default was configured to start the
	// engine with ("" when none was set). Only on the Default entry.
	DefaultModel string `json:"default_model,omitempty"`
}

// InstalledDocumentParseEngines lists the registry's document-parse engines
// whose compose file is materialized under configDir, from disk alone: no
// container probe, no HTTP, no docker. Status is always DocumentParseInstalled
// (it does not say whether the engine runs) and Model is what the engine would
// serve (persisted override, else its default). It is the job handler's answer to
// "is a parser installed on this node right now", and what the heartbeat's
// installed-but-stopped branch reads. Nil when configDir is empty or none are
// installed.
func InstalledDocumentParseEngines(configDir string) []DocumentParseEngine {
	if configDir == "" {
		return nil
	}
	c := &Collector{configDir: configDir}
	var out []DocumentParseEngine
	for _, e := range engine.Default().WithRole(engine.RoleDocumentParse) {
		spec := e.Spec()
		if !c.engineComposeMaterialized(spec.Name) {
			continue
		}
		out = append(out, DocumentParseEngine{
			Engine: spec.Name,
			Model:  c.resolveInstalledModel(spec.Name),
			Format: string(spec.OutputFormat),
			Status: DocumentParseInstalled,
		})
	}
	return out
}

// markDocumentParseDefault flags the entry for the node's default engine. A
// default naming an engine that is not in the list marks nothing: the heartbeat
// advertises what is installed, and a stale default is reported by the job, not
// invented here.
func markDocumentParseDefault(list []DocumentParseEngine, engineName, model string) {
	if engineName == "" {
		return
	}
	for i := range list {
		if list[i].Engine == engineName {
			list[i].Default = true
			list[i].DefaultModel = model
			return
		}
	}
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
	if c.documentParseDefault != nil {
		name, model := c.documentParseDefault()
		markDocumentParseDefault(out, name, model)
	}
	return out
}
