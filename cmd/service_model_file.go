// cmd/service_model_file.go
//
// Operator display for the GGUF a llamacpp/bonsai service loads
// (aceteam-ai/citadel-cli#2201). The value is the one SERVICE_START persisted
// after services.ResolveGGUFModel resolved it, read from the sibling <name>.env
// that every compose start passes with --env-file; this file only renders it.
package cmd

import (
	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	svcports "github.com/aceteam-ai/citadel-cli/services"
)

// servedModelFileFor returns the GGUF a start of s loads, relative to its model
// store, or a short description when none is selected. "" for a service that
// does not select a GGUF.
func servedModelFileFor(s Service, configDir string) string {
	if !svcports.IsGGUFModelEngine(s.Name) {
		return ""
	}
	if s.ComposeFile != "" {
		if composePath, err := platform.ValidatePathWithinDir(configDir, s.ComposeFile); err == nil {
			envPath := compose.SiblingEnvPath(composePath)
			for _, key := range status.EngineModelEnvVars(s.Name) {
				if v, ok := compose.ReadEnvVar(envPath, key); ok && v != "" {
					return v
				}
			}
		}
	}
	if def, ok := status.EngineDefaultModel(s.Name); ok && def != "" {
		return def + " (default)"
	}
	return "none selected (deferred load)"
}

// servedModelFilesByService maps each manifest GGUF service to its model file.
func servedModelFilesByService(manifest *CitadelManifest, configDir string) map[string]string {
	if manifest == nil {
		return nil
	}
	var out map[string]string
	for _, s := range manifest.Services {
		if f := servedModelFileFor(s, configDir); f != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[s.Name] = f
		}
	}
	return out
}

// annotateModelFiles prefixes the NOTE column of each service row that has a
// model file with "model: <file>".
func annotateModelFiles(rows []serviceRow, files map[string]string) {
	for i := range rows {
		if rows[i].kind != string(status.EntityService) {
			continue
		}
		f, ok := files[rows[i].name]
		if !ok {
			continue
		}
		note := "model: " + f
		if rows[i].note != "" {
			note += ", " + rows[i].note
		}
		rows[i].note = note
	}
}
