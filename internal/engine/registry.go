package engine

import (
	"sort"
	"time"

	"github.com/aceteam-ai/citadel-cli/services"
)

// Registry looks up an Engine by name. Populated once, at package init, by
// buildRegistry() below -- a translation of the existing tables, not a new
// source of truth.
type Registry struct {
	engines map[string]Engine
}

// Lookup returns the Engine for name and whether it was found.
func (r *Registry) Lookup(name string) (Engine, bool) {
	e, ok := r.engines[name]
	return e, ok
}

// All returns every registered Engine, sorted by name for deterministic
// iteration (tests and any future printer/lister want a stable order, and
// nothing here needs map iteration's randomness).
func (r *Registry) All() []Engine {
	names := make([]string, 0, len(r.engines))
	for name := range r.engines {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Engine, 0, len(names))
	for _, name := range names {
		out = append(out, r.engines[name])
	}
	return out
}

// NewRegistry builds a Registry from explicit specs, for callers (tests of
// code that consumes the registry) that need a shape the real ServiceMap does
// not have, such as two document-parse engines. Production code uses Default.
func NewRegistry(specs ...EngineSpec) *Registry {
	engines := make(map[string]Engine, len(specs))
	for _, spec := range specs {
		engines[spec.Name] = specEngine{spec: spec}
	}
	return &Registry{engines: engines}
}

// WithRole returns every registered Engine whose Role is role, sorted by name.
func (r *Registry) WithRole(role Role) []Engine {
	var out []Engine
	for _, e := range r.All() {
		if e.Spec().Role == role {
			out = append(out, e)
		}
	}
	return out
}

var defaultRegistry = buildRegistry()

// Default returns the package's Registry, built once at init from the
// existing per-engine tables. See buildRegistry for exactly which table feeds
// which field.
func Default() *Registry {
	return defaultRegistry
}

// readyPathByEngine is the endpoint that answers 200 once each engine's API
// is serving. It is the only copy: internal/worker's readiness probe reads it
// through ReadyPath (citadel #685 slice 3). An engine listed here is probed
// before a request is proxied; an engine missing here is treated as ready.
var readyPathByEngine = map[string]string{
	"vllm":            "/health",
	"sglang":          "/health",
	"unlimited-ocr":   "/v1/models",
	"granite-docling": "/v1/models",
	"llamacpp":        "/v1/models",
	"llamampere":      "/v1/models",
	"bonsai":          "/v1/models",
	"basalt":          "/health", // 503 while loading (basalt.yml --health-loading)
	"ollama":          "/api/tags",
}

// loadEstimateByEngine is the coarse per-engine cold-start estimate used for
// the warming ETA. It is the only copy: internal/worker's swap and readiness
// code read it through LoadEstimate (citadel #685 slice 3). Bonsai can build
// its image on first start; the others are cached-image loads of tens of
// seconds to a couple of minutes. Every ServiceMap engine has an entry, so a
// registered engine never reads as zero.
var loadEstimateByEngine = map[string]time.Duration{
	"bonsai":          3 * time.Minute,
	"basalt":          3 * time.Minute,
	"vllm":            90 * time.Second,
	"sglang":          90 * time.Second,
	"unlimited-ocr":   90 * time.Second,
	"granite-docling": 90 * time.Second,
	"llamampere":      90 * time.Second,
	// The remaining ServiceMap engines (llamacpp, ollama, and the non-chat
	// engines below) have no specific estimate.
	"llamacpp":   FallbackLoadEstimate,
	"ollama":     FallbackLoadEstimate,
	"diffusers":  FallbackLoadEstimate,
	"extraction": FallbackLoadEstimate,
	"transcribe": FallbackLoadEstimate,
	"kokoro":     FallbackLoadEstimate,
	"tei":        FallbackLoadEstimate,
	"omnivoice":  FallbackLoadEstimate,
	"sanotts":    FallbackLoadEstimate,
}

// FallbackLoadEstimate is the cold-start estimate for an engine with no
// specific entry, and for a backend name that is not registered at all.
const FallbackLoadEstimate = 60 * time.Second

// ReadyPath returns the readiness endpoint for the named engine and whether
// it has one. An unregistered name, or a registered engine without a
// readiness endpoint, returns ("", false).
func ReadyPath(name string) (string, bool) {
	e, ok := Default().Lookup(name)
	if !ok || e.Spec().ReadyPath == "" {
		return "", false
	}
	return e.Spec().ReadyPath, true
}

// LoadEstimate returns the cold-start estimate for the named engine. It is a
// total function: an unregistered name gets FallbackLoadEstimate.
func LoadEstimate(name string) time.Duration {
	if e, ok := Default().Lookup(name); ok && e.Spec().LoadEstimate > 0 {
		return e.Spec().LoadEstimate
	}
	return FallbackLoadEstimate
}

// selfProvisioningEngines is a literal copy of internal/jobs's
// selfProvisioningEngines (internal/jobs/model_cache_pull.go) -- engines
// whose compose file owns its weights, so MODEL_CACHE_PULL is a no-op for
// them. Copied, not imported, per this package's leaf constraint; verified
// against the real table by TestRegistryEquivalence via the exported
// jobs.IsSelfProvisioningEngine accessor.
var selfProvisioningEngines = map[string]bool{
	"tei":           true,
	"diffusers":     true,
	"kokoro":        true,
	"transcribe":    true,
	"unlimited-ocr": true,
	"extraction":    true,
	"omnivoice":     true,
	"sanotts":       true,
}

// composeKindEngines lists the services.ServiceMap engines that are
// EngineKind=NativeProcess rather than ComposeService. Only ollama today
// (design doc §2's coverage table: "ollama | NativeProcess (fixed port)").
var nativeProcessEngines = map[string]bool{
	"ollama": true,
}

// dialectByEngine assigns each engine's PRIMARY request dialect per design
// doc §1e/§2. This is new synthesis, not a translation of an existing table
// (none exists) -- see RequestDialect's doc comment in types.go for what the
// zero value means and why tei/diffusers/extraction/transcribe/kokoro get it.
//
// vllm is deliberately assigned OpenAIChat even though
// internal/worker/llm_inference.go's executeVLLM dynamically picks BETWEEN
// OpenAIChat (payload.Messages set) and OpenAICompletions (prompt-only) --
// EngineSpec has one Dialect field, and design doc §2's own coverage table
// lists vllm as supporting both. Chat is the primary/gateway-routed path
// today (see internal/gateway/chat_route.go); the completions fallback is
// not lost, just not representable as a second value in this slice's single-
// Dialect shape. A later slice (Phase B, three dialect implementations) is
// where this gets revisited if a real caller needs both.
var dialectByEngine = map[string]RequestDialect{
	"vllm":            OpenAIChat,
	"sglang":          CompletionsOnly,
	"ollama":          OllamaNative,
	"llamacpp":        OpenAIChat,
	"llamampere":      OpenAIChat,
	"bonsai":          OpenAIChat,
	"basalt":          OpenAIChat,
	"unlimited-ocr":   OpenAIChat,
	"granite-docling": OpenAIChat,
}

// buildRegistry translates the existing per-engine tables into one EngineSpec
// per services.ServiceMap engine. This is Phase A from design-engine-adapter.md
// §3: a translation layer, not new logic. Every field either calls an
// existing table directly (services/internal/status, both importable here)
// or reads one of the tables above (selfProvisioningEngines is still a copy
// of a table in internal/jobs, which this leaf must not import; see types.go).
//
// Deliberately does NOT fix any gap it encounters (see llamacpp's absent
// DefaultModel, sglang's absent ModelEnvVar, etc. below) -- moved, not
// changed, so TestRegistryEquivalence can assert byte-for-byte parity with
// the tables it mirrors.
func buildRegistry() *Registry {
	engines := make(map[string]Engine, len(services.ServiceMap))
	for name := range services.ServiceMap {
		engines[name] = specEngine{spec: buildSpec(name)}
	}
	return &Registry{engines: engines}
}

func buildSpec(name string) EngineSpec {
	kind := ComposeService
	if nativeProcessEngines[name] {
		kind = NativeProcess
	}

	hostPortEnvVar, _ := services.HostPortEnvVarName(name)

	var cacheDir string
	var cacheFamily services.CacheFamily
	if c, ok := services.EngineCacheDirs[name]; ok {
		cacheDir = c.Dir
		cacheFamily = c.Family
	}

	var defaultModel *string
	if v, ok := defaultModelByEngine[name]; ok {
		defaultModel = &v
	}

	return EngineSpec{
		Name:             name,
		Kind:             kind,
		HostPort:         HostPortForName(name),
		HostPortEnvVar:   hostPortEnvVar,
		CacheDir:         cacheDir,
		CacheFamily:      cacheFamily,
		Dialect:          dialectByEngine[name],
		ReadyPath:        readyPathByEngine[name],
		LoadEstimate:     loadEstimateByEngine[name],
		VRAMEstimateMB:   vramEstimateMBByEngine[name],
		ModelEnvVar:      copyStringSlice(modelEnvVarsByEngine[name]),
		DefaultModel:     defaultModel,
		IdleCapable:      stringInSlice(idleCapableEngineNames, name),
		EmbeddingCapable: stringInSlice(embeddingCapableEngineNames, name),
		ManagedProbe:     stringInSlice(managedProbeEngineNames, name),
		MetricsPort:      services.InferenceMetricsPorts()[name],
		SelfProvisioning: selfProvisioningEngines[name],
		Role:             roleByEngine[name],
		OutputFormat:     outputFormatByEngine[name],
	}
}

// copyStringSlice returns a fresh copy of vars, or nil when vars is nil --
// mirroring the nil-vs-empty distinction internal/status.EngineModelEnvVars
// used to preserve for its callers (a nil ModelEnvVar means "no entry in the
// table", not "an entry with zero variables").
func copyStringSlice(vars []string) []string {
	if vars == nil {
		return nil
	}
	out := make([]string, len(vars))
	copy(out, vars)
	return out
}

func stringInSlice(list []string, name string) bool {
	for _, v := range list {
		if v == name {
			return true
		}
	}
	return false
}
