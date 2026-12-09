// cmd/service_model_store.go
//
// cmd-side glue for the operator-configured model store root per engine
// (aceteam-ai/citadel-cli#2203). services.ResolveModelStore owns what a
// configured path means and services.ModelStoreComposeEnv owns the compose
// variables; this file reads the manifest, installs the provider the job
// handlers use, wires the start paths and renders `citadel services`.
package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"

	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/jobs"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	svcports "github.com/aceteam-ai/citadel-cli/services"
)

// modelStoreConfigOf extracts the model-store configuration from a manifest.
func modelStoreConfigOf(m *CitadelManifest) svcports.ModelStoreConfig {
	if m == nil {
		return svcports.ModelStoreConfig{}
	}
	return svcports.ModelStoreConfig{Roots: m.ModelStore, AllowForeignOwner: m.ModelStoreAllowForeignOwner}
}

// readNodeModelStoreConfig reads the node manifest (--node-dir aware) on every
// call, so an APPLY_DEVICE_CONFIG change applies to the next job.
func readNodeModelStoreConfig() svcports.ModelStoreConfig {
	manifest, _, err := findAndReadManifest()
	if err != nil {
		return svcports.ModelStoreConfig{}
	}
	return modelStoreConfigOf(manifest)
}

// nodeModelStoreConfig is a seam so a test can supply a fixture config without
// touching the node manifest.
var nodeModelStoreConfig = readNodeModelStoreConfig

func init() {
	jobs.SetModelStoreConfigProvider(func() svcports.ModelStoreConfig { return nodeModelStoreConfig() })
}

// defaultModelStoreRoot is the Citadel-owned default directory for an engine:
// ~/citadel-cache/<EngineCacheDirs dir>.
func defaultModelStoreRoot(engine string) string {
	cache, ok := svcports.EngineCacheDirs[engine]
	if !ok {
		return ""
	}
	base, err := cacheBaseDirectory()
	if err != nil {
		return filepath.Join("citadel-cache", cache.Dir)
	}
	return filepath.Join(base, cache.Dir)
}

// modelStoreEnvFor normalizes env's model-store entries for serviceName from
// cfg. Entries are explicit and empty for an unset or refused store (so the
// compose default renders the pre-#2203 mount) and the error is the refusal.
func modelStoreEnvFor(env []string, serviceName string, cfg svcports.ModelStoreConfig) ([]string, error) {
	return svcports.ModelStoreComposeEnv(env, serviceName, cfg, defaultModelStoreRoot(serviceName))
}

// requireComposeConsumesModelStore makes sure the compose file about to be used
// mounts the configured store; a stale or hand-edited file would keep mounting
// the default while MODEL_CACHE_PULL fills the configured one. An unedited
// template from an older citadel is first upgraded in place.
func requireComposeConsumesModelStore(serviceName, composeFilePath string) error {
	read := func() (string, error) {
		data, err := os.ReadFile(composeFilePath)
		return string(data), err
	}
	content, err := read()
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", composeFilePath, err)
	}
	if svcports.ComposeConsumesModelStore(content, serviceName) {
		return nil
	}
	if isEmbeddedService(serviceName) && filepath.Base(composeFilePath) == serviceName+".yml" &&
		filepath.Base(filepath.Dir(composeFilePath)) == "services" {
		selected := svcports.SelectComposeForHost(serviceName, runtime.GOOS, platform.NvidiaGPUCountForCompose)
		if selected.Embedded {
			if _, err := compose.RefreshStaleKnownCompose(composeFilePath, serviceName, selected.Content, resolveNodeDirOverride()); err != nil {
				return fmt.Errorf("refresh stale compose file for %s: %w", serviceName, err)
			}
			if content, err = read(); err == nil && svcports.ComposeConsumesModelStore(content, serviceName) {
				return nil
			}
		}
	}
	return fmt.Errorf("model_store is set for %s but %s does not reference its model-store variables (a hand-edited compose file); remove the edit so citadel can re-materialize it, or remove model_store", serviceName, filepath.Base(composeFilePath))
}

// modelStoreLine is one engine's row of the Model stores section.
type modelStoreLine struct{ engine, text string }

// modelStoreLines describes the store of every manifest service that honors
// model_store, plus any engine the manifest configures a store for, so a
// refused or stopped service is still visible.
func modelStoreLines(manifest *CitadelManifest) []modelStoreLine {
	if manifest == nil {
		return nil
	}
	cfg := modelStoreConfigOf(manifest)
	seen := map[string]bool{}
	for _, s := range manifest.Services {
		if _, ok := svcports.ModelStoreEnvVarName(s.Name); ok {
			seen[s.Name] = true
		}
	}
	for engine := range cfg.Roots {
		seen[engine] = true
	}
	var lines []modelStoreLine
	for engine := range seen {
		lines = append(lines, modelStoreLine{engine, describeModelStore(engine, cfg)})
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].engine < lines[j].engine })
	return lines
}

func describeModelStore(engine string, cfg svcports.ModelStoreConfig) string {
	if err := svcports.ValidateModelStoreConfig(cfg); err != nil {
		return fmt.Sprintf("REFUSED (%v)", err)
	}
	store, err := svcports.ResolveModelStore(engine, cfg, defaultModelStoreRoot(engine))
	if err != nil {
		return fmt.Sprintf("REFUSED (%v)", err)
	}
	return store.Describe()
}

// printModelStoreSection prints the resolved model store per engine.
func printModelStoreSection(w io.Writer, lines []modelStoreLine) {
	if len(lines) == 0 {
		return
	}
	fmt.Fprintln(w, "\nModel stores (mounted at /models; applied at the next start of each service):")
	for _, l := range lines {
		fmt.Fprintf(w, "  %s: %s\n", l.engine, l.text)
	}
}
