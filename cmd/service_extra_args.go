// cmd/service_extra_args.go
//
// Operator display for the aceteam-ai/citadel-cli#2200 per-service llama-server
// `extra_args`. The allowlist and its refusals live in services/extra_args.go;
// this file only renders what a start would actually apply.
package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	svcports "github.com/aceteam-ai/citadel-cli/services"
)

// extraArgsSummary returns a one-line description of the manifest extra_args a
// start of s would apply, or "" when s sets none. A list the allowlist refuses
// is shown as the refusal, because that is what `citadel run` would report.
func extraArgsSummary(s Service) string {
	if len(s.ExtraArgs) == 0 {
		return ""
	}
	if _, err := svcports.ValidateExtraArgs(s.Name, s.ExtraArgs); err != nil {
		return fmt.Sprintf("REFUSED (%v)", err)
	}
	return svcports.EffectiveExtraArgs(s.Name, s.ExtraArgs)
}

// extraArgsByService maps each manifest service with extra_args to its summary.
func extraArgsByService(manifest *CitadelManifest) map[string]string {
	if manifest == nil {
		return nil
	}
	var out map[string]string
	for _, s := range manifest.Services {
		if summary := extraArgsSummary(s); summary != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[s.Name] = summary
		}
	}
	return out
}

// requireComposeConsumesExtraArgs makes sure the compose file about to be used
// actually references the service's extra-args variable; a file that does not
// would silently ignore the manifest flags. An unedited template from an older
// citadel (its hash is a known one) is first upgraded in place to the current
// template of the same GPU flavor, because a node upgraded by a path that has
// not yet run the versioned refresh sweep must not be told its untouched file
// is hand-edited. A genuinely hand-edited file is refused.
func requireComposeConsumesExtraArgs(serviceName, composeFilePath string) error {
	read := func() (string, error) {
		data, err := os.ReadFile(composeFilePath)
		return string(data), err
	}
	content, err := read()
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", composeFilePath, err)
	}
	if svcports.ComposeConsumesExtraArgs(content, serviceName) {
		return nil
	}
	if isEmbeddedService(serviceName) && filepath.Base(composeFilePath) == serviceName+".yml" &&
		filepath.Base(filepath.Dir(composeFilePath)) == "services" {
		selected := svcports.SelectComposeForHost(serviceName, runtime.GOOS, platform.NvidiaGPUCountForCompose)
		if selected.Embedded {
			if _, err := compose.RefreshStaleKnownCompose(composeFilePath, serviceName, selected.Content, resolveNodeDirOverride()); err != nil {
				return fmt.Errorf("refresh stale compose file for %s: %w", serviceName, err)
			}
			if content, err = read(); err == nil && svcports.ComposeConsumesExtraArgs(content, serviceName) {
				return nil
			}
		}
	}
	return fmt.Errorf("extra_args is set but %s does not reference its extra-args variable (a hand-edited compose file); remove the edit so citadel can re-materialize it, or remove extra_args", filepath.Base(composeFilePath))
}
