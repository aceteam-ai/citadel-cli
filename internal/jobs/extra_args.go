// internal/jobs/extra_args.go
//
// Job-side glue for the aceteam-ai/citadel-cli#2200 per-service llama-server
// `extra_args` (the allowlist and compose env live in services/extra_args.go).
package jobs

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// manifestServiceExtraArgsFromFile reads the manifest at manifestPath
// (best-effort) and returns the `extra_args:` list for serviceName, or nil when
// the file is unreadable/unparseable or the service is absent or sets none.
// Mirrors manifestServiceBindFromFile.
func manifestServiceExtraArgsFromFile(manifestPath, serviceName string) []string {
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil
	}
	var doc struct {
		Services []struct {
			Name      string   `yaml:"name"`
			ExtraArgs []string `yaml:"extra_args"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil
	}
	for _, s := range doc.Services {
		if s.Name == serviceName {
			return s.ExtraArgs
		}
	}
	return nil
}

// extraArgsComposeEnvFromManifest normalizes env's CITADEL_<SVC>_EXTRA_ARGS
// entry from the manifest at manifestPath, for the best-effort compose-up paths
// (APPLY_DEVICE_CONFIG and the legacy llama.cpp model-swap restart). An invalid
// list degrades to the explicit empty entry plus a returned error for the caller
// to log, never to unvalidated flags or an inherited ambient value. env is
// returned unchanged for a service that does not honor the field.
func extraArgsComposeEnvFromManifest(env []string, manifestPath, serviceName string) ([]string, error) {
	return services.ExtraArgsComposeEnv(env, serviceName, manifestServiceExtraArgsFromFile(manifestPath, serviceName))
}

// requireComposeConsumesExtraArgs makes sure the compose file about to be used
// references the service's extra-args variable; a file that does not would
// silently ignore the manifest flags. An unedited template from an older
// citadel (its hash is a known one) is first upgraded in place to the current
// template of the same GPU flavor; a genuinely hand-edited file is refused.
func (h *ServiceHandler) requireComposeConsumesExtraArgs(serviceName, composePath string) error {
	ok, err := h.composeConsumes(serviceName, composePath, func(content string) bool {
		return services.ComposeConsumesExtraArgs(content, serviceName)
	})
	if err != nil {
		return err
	}
	if !ok {
		name, _ := services.ExtraArgsEnvVarName(serviceName)
		return fmt.Errorf("extra_args is set for %s but its compose file does not reference %s (a hand-edited compose file); remove the edit so citadel can re-materialize it, or remove extra_args", serviceName, name)
	}
	return nil
}

// composeConsumes reports whether the compose file at composePath satisfies
// consumes, first upgrading an unedited stale template of an embedded service
// in place (shared by the extra_args and model_store checks). A false result
// with a nil error means the file is genuinely hand-edited.
func (h *ServiceHandler) composeConsumes(serviceName, composePath string, consumes func(content string) bool) (bool, error) {
	data, err := os.ReadFile(composePath)
	if err != nil {
		return false, fmt.Errorf("cannot read compose file for %s: %w", serviceName, err)
	}
	if consumes(string(data)) {
		return true, nil
	}
	if _, ok := services.ServiceMap[serviceName]; ok && composePath == filepath.Join(h.ConfigDir, "services", serviceName+".yml") {
		gpuCount := h.gpuCount
		if gpuCount == nil {
			gpuCount = platform.NvidiaGPUCountForCompose
		}
		selected := services.SelectComposeForHost(serviceName, runtime.GOOS, gpuCount)
		override := strings.TrimSpace(os.Getenv("CITADEL_NODE_DIR"))
		if selected.Embedded {
			// With unknown GPU evidence SelectComposeForHost preserves the
			// existing flavor and hands back the CUDA template, while the file on
			// disk may be the untouched CPU variant (#2218): refusing that as
			// "hand-edited" would be misleading. Try the CPU variant template as
			// well; RefreshStaleKnownCompose only upgrades a known file of the
			// SAME flavor, so a flavor mismatch is a safe no-op.
			candidates := []string{selected.Content}
			if selected.PreserveExisting && services.HasCPUComposeVariant(serviceName) {
				candidates = append(candidates, services.SelectComposeForHost(serviceName, runtime.GOOS, func() int { return 0 }).Content)
			}
			for _, candidate := range candidates {
				if _, err := compose.RefreshStaleKnownCompose(composePath, serviceName, candidate, override); err != nil {
					return false, fmt.Errorf("refresh stale compose file for %s: %w", serviceName, err)
				}
				if data, err = os.ReadFile(composePath); err == nil && consumes(string(data)) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
