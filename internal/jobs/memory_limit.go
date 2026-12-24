// internal/jobs/memory_limit.go
//
// Job-side glue for the aceteam-ai/citadel-cli#2171 per-service memory cap
// (`memory_limit`; the parser and compose env live in services/memory_limit.go).
package jobs

import (
	"fmt"
	"os"

	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// manifestServiceMemoryLimitFromFile reads the manifest at manifestPath
// (best-effort) and returns the `memory_limit:` value for serviceName, or ""
// when the file is unreadable/unparseable or the service is absent or sets
// none. Mirrors manifestServiceExtraArgsFromFile.
func manifestServiceMemoryLimitFromFile(manifestPath, serviceName string) string {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return ""
	}
	var doc struct {
		Services []struct {
			Name        string `yaml:"name"`
			MemoryLimit string `yaml:"memory_limit"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return ""
	}
	for _, s := range doc.Services {
		if s.Name == serviceName {
			return s.MemoryLimit
		}
	}
	return ""
}

// memoryLimitComposeEnvFromManifest normalizes env's CITADEL_<SVC>_MEM_LIMIT
// entry from the manifest at manifestPath. An invalid value degrades to the
// explicit empty entry (no cap) plus a returned error: the strict start path
// refuses on it, the best-effort paths log it. env is returned unchanged for a
// service that does not honor the field.
func memoryLimitComposeEnvFromManifest(env []string, manifestPath, serviceName string) ([]string, error) {
	return services.MemoryLimitComposeEnv(env, serviceName, manifestServiceMemoryLimitFromFile(manifestPath, serviceName))
}

// requireComposeConsumesMemoryLimit makes sure the compose file about to be
// used sets mem_limit and memswap_limit from the service's memory-cap
// variable; a file that does not would run the engine uncapped (or capped
// with swap). An unedited older template is upgraded in place first; a
// hand-edited file is refused.
func (h *ServiceHandler) requireComposeConsumesMemoryLimit(serviceName, composePath string) error {
	ok, err := h.composeConsumes(serviceName, composePath, func(content string) bool {
		return services.ComposeConsumesMemoryLimit(content, serviceName)
	})
	if err != nil {
		return err
	}
	if !ok {
		name, _ := services.MemoryLimitEnvVarName(serviceName)
		return fmt.Errorf("memory_limit is set for %s but its compose file does not set mem_limit and memswap_limit from %s (a hand-edited compose file); remove the edit so citadel can re-materialize it, or remove memory_limit", serviceName, name)
	}
	return nil
}
