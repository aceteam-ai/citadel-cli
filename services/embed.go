// services/embed.go
package services

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
)

// OllamaCompose and LlamacppCompose live in the per-hardware variant table
// (services/variants.go) so choosing a Darwin CPU or Linux GPU/CPU template is
// data, not a build tag (citadel-cli#1367). Every other engine's compose is
// embedded directly below.

//go:embed compose/vllm.yml
var VLLMCompose string

//go:embed compose/sglang.yml
var SGLangCompose string

//go:embed compose/extraction.yml
var ExtractionCompose string

//go:embed compose/transcribe.yml
var TranscribeCompose string

//go:embed compose/diffusers.yml
var DiffusersCompose string

//go:embed compose/bonsai.yml
var BonsaiCompose string

//go:embed compose/kokoro.yml
var KokoroCompose string

//go:embed compose/tei.yml
var TEICompose string

//go:embed compose/unlimited-ocr.yml
var UnlimitedOCRCompose string

// UnlimitedOCRDockerfile is the build-context Dockerfile that derives the
// Unlimited-OCR image from its digest-pinned base and adds the packages the
// model's remote code imports (citadel-cli#2347).
//
//go:embed compose/unlimited-ocr/Dockerfile
var UnlimitedOCRDockerfile string

//go:embed compose/omnivoice.yml
var OmniVoiceCompose string

//go:embed compose/sanotts.yml
var SanottsCompose string

//go:embed compose/granite-docling.yml
var GraniteDoclingCompose string

//go:embed compose/llamampere.yml
var LlamAmpereCompose string

// BonsaiDockerfile is the build-context Dockerfile for the bonsai service. It is
// materialized to <config>/services/bonsai/Dockerfile (see WriteAuxFiles) so the
// compose `build.context: ./bonsai` resolves on the node.
//
//go:embed compose/bonsai/Dockerfile
var BonsaiDockerfile string

//go:embed compose/basalt.yml
var BasaltCompose string

// BasaltDockerfile is the build-context Dockerfile for the basalt service; its
// header says what it pins (citadel-cli#2613).
//
//go:embed compose/basalt/Dockerfile
var BasaltDockerfile string

// ServiceMap provides a lookup for pre-packaged service compose files. It is
// the host-default slice of EngineVariants (services/variants.go): on darwin it
// carries the CPU/arm64 ollama and llamacpp templates, elsewhere the Linux base
// templates. Engines explicitly unsupported on darwin still fall back to their
// Linux template here, as the old build-tagged embeds did; the target policy is
// what removes them from availableServicesFor.
var ServiceMap map[string]string

func init() {
	ServiceMap = buildServiceMap(runtime.GOOS)
}

// buildServiceMap materialises the host-default embed table. Kept as a pure
// function of GOOS so tests can exercise the darwin selection on Linux CI.
func buildServiceMap(goos string) map[string]string {
	hostTarget := targetForGOOS(goos)
	services := make(map[string]string, len(EngineVariants))
	for name := range EngineVariants {
		if content, ok := ComposeForTarget(name, hostTarget); ok {
			services[name] = content
			continue
		}
		// An unsupported target is still materialisable from its Linux base for
		// compatibility; only availability/start policy withholds it.
		services[name], _ = ComposeForTarget(name, TargetLinuxNVIDIA)
	}
	return services
}

// ServiceAuxFiles maps a service name to auxiliary build-context files
// (path relative to the node's services/ dir -> content) that must be
// materialized alongside the service's <name>.yml for it to start.
//
// bonsai is the first embedded service that BUILDS its image from a Dockerfile
// (every other entry uses a prebuilt image:), so its compose
// `build.context: ./bonsai` needs services/bonsai/Dockerfile on disk. Without
// this the .yml materializes fine but `docker compose build` on the node fails
// with "Dockerfile not found".
var ServiceAuxFiles = map[string]map[string]string{
	"bonsai": {
		filepath.Join("bonsai", "Dockerfile"): BonsaiDockerfile,
	},
	"basalt": {
		filepath.Join("basalt", "Dockerfile"): BasaltDockerfile,
	},
	"unlimited-ocr": {
		filepath.Join("unlimited-ocr", "Dockerfile"): UnlimitedOCRDockerfile,
	},
}

// WriteAuxFiles materializes any build-context files a service needs into
// servicesDir (the node's <config>/services directory). It is idempotent and a
// no-op for services with no aux files. Callers invoke it wherever they
// materialize a service's <name>.yml so a build-based service is startable.
func WriteAuxFiles(servicesDir, name string) error {
	aux, ok := ServiceAuxFiles[name]
	if !ok {
		return nil
	}
	for rel, content := range aux {
		dest := filepath.Join(servicesDir, rel)
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return fmt.Errorf("create build-context dir for %s: %w", name, err)
		}
		if err := os.WriteFile(dest, []byte(content), 0644); err != nil {
			return fmt.Errorf("write build-context file %s: %w", rel, err)
		}
	}
	return nil
}

// darwinCapableServices and linuxOnlyServices were removed by
// citadel-cli#1367: EngineVariants (services/variants.go) now owns both the
// darwin allow-list and the CUDA-only classification as explicit per-target
// data.

// availableServicesFor returns the sorted service names available on the given
// GOOS. On darwin, engines whose darwin-cpu variant is Unsupported are filtered
// out; every other OS gets the full ServiceMap. It is split from
// GetAvailableServices so the GOOS filter is unit-testable off-host (this build
// runs on linux CI).
func availableServicesFor(goos string) []string {
	target := targetForGOOS(goos)
	keys := make([]string, 0, len(ServiceMap))
	for k := range ServiceMap {
		if !VariantSupported(k, target) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// GetAvailableServices returns a sorted list of service names this build can
// deploy on the current OS. On macOS the list excludes CUDA-only engines so a
// Mac never advertises an engine it cannot start (citadel-cli#1042).
func GetAvailableServices() []string {
	return availableServicesFor(runtime.GOOS)
}
