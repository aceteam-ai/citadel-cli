// cmd/service_extra_args.go
//
// Operator display for the aceteam-ai/citadel-cli#2200 per-service llama-server
// `extra_args`. The allowlist and its refusals live in services/extra_args.go;
// this file only renders what a start would actually apply.
package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"

	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	nativeservices "github.com/aceteam-ai/citadel-cli/internal/services"
	svcports "github.com/aceteam-ai/citadel-cli/services"
)

// extraArgsCategory classifies how the next start of a service treats its
// manifest extra_args, so the operator surfaces can label the three outcomes
// separately (aceteam-ai/citadel-cli#2218): rendered into the compose command,
// refused by the start, or not applied at all because the service resolves to
// a native engine.
type extraArgsCategory int

const (
	extraArgsApplied extraArgsCategory = iota
	extraArgsRefused
	extraArgsNative
)

// extraArgsEntry is the display form of one service's extra_args list: the
// rendered args (or the refusal text) plus its category.
type extraArgsEntry struct {
	text     string
	category extraArgsCategory
}

// extraArgsEntryFor classifies s's extra_args for the operator surfaces. The
// second result is false when s sets no list at all.
func extraArgsEntryFor(s Service) (extraArgsEntry, bool) {
	if len(s.ExtraArgs) == 0 {
		return extraArgsEntry{}, false
	}
	if _, err := svcports.ValidateExtraArgs(s.Name, s.ExtraArgs); err != nil {
		return extraArgsEntry{fmt.Sprintf("REFUSED (%v)", err), extraArgsRefused}, true
	}
	entry := extraArgsEntry{text: svcports.EffectiveExtraArgs(s.Name, s.ExtraArgs)}
	if serviceResolvesNative(s) {
		entry.category = extraArgsNative
	}
	return entry, true
}

// serviceResolvesNative mirrors the start-path resolution (determineServiceType)
// for display, WITHOUT its interactive macOS/ollama tip: a service that resolves
// to native never gets its compose-rendered manifest settings applied, so its
// extra_args must not be listed as "applied at the next start".
func serviceResolvesNative(s Service) bool {
	if s.Type == "native" {
		return true
	}
	if s.Type == "docker" {
		return false
	}
	return nativeservices.IsNativeAvailable(s.Name)
}

// extraArgsSummary returns a one-line description of the manifest extra_args a
// start of s would apply, or "" when s sets none. A list the allowlist refuses
// is shown as the refusal, because that is what `citadel run` would report.
func extraArgsSummary(s Service) string {
	entry, ok := extraArgsEntryFor(s)
	if !ok {
		return ""
	}
	return entry.text
}

// extraArgsByService maps each manifest service with extra_args to its display
// entry (rendered args, refusal, and whether it is applied at all).
func extraArgsByService(manifest *CitadelManifest) map[string]extraArgsEntry {
	if manifest == nil {
		return nil
	}
	var out map[string]extraArgsEntry
	for _, s := range manifest.Services {
		if entry, ok := extraArgsEntryFor(s); ok {
			if out == nil {
				out = map[string]extraArgsEntry{}
			}
			out[s.Name] = entry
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
	return requireComposeConsumesExtraArgsForHost(serviceName, composeFilePath, runtime.GOOS,
		platform.NvidiaGPUCountForCompose, resolveNodeDirOverride())
}

// requireComposeConsumesExtraArgsForHost is the hermetic core of
// requireComposeConsumesExtraArgs: goos, the GPU probe and the node-dir
// override are injected so the start-path contract is testable without probing
// the host (aceteam-ai/citadel-cli#2218).
func requireComposeConsumesExtraArgsForHost(serviceName, composeFilePath, goos string, gpuCount func() int, override string) error {
	ok, err := composeConsumesForHost(serviceName, composeFilePath, goos, gpuCount, override, func(content string) bool {
		return svcports.ComposeConsumesExtraArgs(content, serviceName)
	})
	if err != nil || ok {
		return err
	}
	return fmt.Errorf("extra_args is set but %s does not reference its extra-args variable (a hand-edited compose file); remove the edit so citadel can re-materialize it, or remove extra_args", filepath.Base(composeFilePath))
}

// requireComposeConsumesMemoryLimit makes sure the compose file about to be
// used sets mem_limit and memswap_limit from the service's memory-cap variable
// (aceteam-ai/citadel-cli#2171); a file that does not would silently run the
// engine uncapped, or capped with swap. Same stale-template upgrade and
// hand-edit refusal as requireComposeConsumesExtraArgs.
func requireComposeConsumesMemoryLimit(serviceName, composeFilePath string) error {
	return requireComposeConsumesMemoryLimitForHost(serviceName, composeFilePath, runtime.GOOS,
		platform.NvidiaGPUCountForCompose, resolveNodeDirOverride())
}

// requireComposeConsumesMemoryLimitForHost is the hermetic core of
// requireComposeConsumesMemoryLimit.
func requireComposeConsumesMemoryLimitForHost(serviceName, composeFilePath, goos string, gpuCount func() int, override string) error {
	ok, err := composeConsumesForHost(serviceName, composeFilePath, goos, gpuCount, override, func(content string) bool {
		return svcports.ComposeConsumesMemoryLimit(content, serviceName)
	})
	if err != nil || ok {
		return err
	}
	return fmt.Errorf("memory_limit is set but %s does not set mem_limit and memswap_limit from its memory-cap variable (a hand-edited compose file); remove the edit so citadel can re-materialize it, or remove memory_limit", filepath.Base(composeFilePath))
}

// composeConsumesForHost reports whether the compose file satisfies consumes,
// first upgrading an unedited stale template of an embedded service in place.
// A false result with a nil error means the file is genuinely hand-edited.
func composeConsumesForHost(serviceName, composeFilePath, goos string, gpuCount func() int, override string, consumes func(content string) bool) (bool, error) {
	read := func() (string, error) {
		data, err := os.ReadFile(composeFilePath)
		return string(data), err
	}
	content, err := read()
	if err != nil {
		return false, fmt.Errorf("cannot read %s: %w", composeFilePath, err)
	}
	if consumes(content) {
		return true, nil
	}
	if isEmbeddedService(serviceName) && filepath.Base(composeFilePath) == serviceName+".yml" &&
		filepath.Base(filepath.Dir(composeFilePath)) == "services" {
		selected := svcports.SelectComposeForHost(serviceName, goos, gpuCount)
		if selected.Embedded {
			// With unknown GPU evidence SelectComposeForHost preserves the
			// existing flavor and hands back the CUDA template, while the file on
			// disk may be the untouched CPU variant (#2218): refusing that as
			// "hand-edited" would be misleading. Try the CPU variant template as
			// well; RefreshStaleKnownCompose only upgrades a known file of the
			// SAME flavor, so a flavor mismatch is a safe no-op.
			candidates := []string{selected.Content}
			if selected.PreserveExisting && svcports.HasCPUComposeVariant(serviceName) {
				candidates = append(candidates, svcports.SelectComposeForHost(serviceName, goos, func() int { return 0 }).Content)
			}
			for _, candidate := range candidates {
				if _, err := compose.RefreshStaleKnownCompose(composeFilePath, serviceName, candidate, override); err != nil {
					return false, fmt.Errorf("refresh stale compose file for %s: %w", serviceName, err)
				}
				if content, err = read(); err == nil && consumes(content) {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// extraArgsSection prints one labeled block of the sorted entries whose
// category matches, or nothing when the category has no entries (#2218: refused
// and native entries must not hide under "applied at the next start").
func extraArgsSection(w io.Writer, names []string, entries map[string]extraArgsEntry, category extraArgsCategory, header string) {
	var lines []string
	for _, name := range names {
		if entries[name].category == category {
			lines = append(lines, fmt.Sprintf("  %s: %s", name, entries[name].text))
		}
	}
	if len(lines) == 0 {
		return
	}
	fmt.Fprintln(w, "\n"+header)
	for _, line := range lines {
		fmt.Fprintln(w, line)
	}
}

// printExtraArgsSection lists every manifest service that sets extra_args,
// running or not, labeled by what its next start will do with the list: applied,
// refused, or not applied because the service resolves to native. Prints
// nothing when no service sets any.
func printExtraArgsSection(w io.Writer, extraArgs map[string]extraArgsEntry) {
	if len(extraArgs) == 0 {
		return
	}
	names := make([]string, 0, len(extraArgs))
	for name := range extraArgs {
		names = append(names, name)
	}
	sort.Strings(names)
	extraArgsSection(w, names, extraArgs, extraArgsApplied,
		"Effective extra_args (applied at the next start of each service):")
	extraArgsSection(w, names, extraArgs, extraArgsRefused,
		"Refused extra_args (NOT applied; the next start fails until they are fixed or removed):")
	extraArgsSection(w, names, extraArgs, extraArgsNative,
		"extra_args NOT applied (these services resolve to native; pin `type: docker` to apply them):")
}

// extraArgsNote renders the NOTE-column fragment for one entry (#2218: a native
// entry says so instead of implying the args are applied).
func extraArgsNote(entry extraArgsEntry) string {
	note := "extra_args: " + entry.text
	if entry.category == extraArgsNative {
		note += " (native engine; not applied)"
	}
	return note
}
