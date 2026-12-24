package services

import "sort"

// HardwareTarget names the host hardware an embedded compose variant is for.
// It replaces the darwin build tags and the hand-kept allow/deny maps that used
// to encode the same policy in three places (citadel-cli#1367). The values are
// data: a new target is a new variant entry, not a new build tag plus a filter
// map plus a test edit.
type HardwareTarget string

const (
	// TargetLinuxNVIDIA is a Linux host with an NVIDIA GPU. The embedded base
	// compose templates reserve the nvidia runtime.
	TargetLinuxNVIDIA HardwareTarget = "linux-nvidia"
	// TargetLinuxCPU is a Linux host with no NVIDIA GPU. Only engines with a
	// CPU-capable compose variant are advertised/runnable there.
	TargetLinuxCPU HardwareTarget = "linux-cpu"
	// TargetDarwinCPU is macOS, which exposes no NVIDIA GPU to Linux containers.
	TargetDarwinCPU HardwareTarget = "darwin-cpu"
	// TargetLinuxROCM is an AMD ROCm host. Detection does not produce it yet;
	// it exists so adding a ROCm engine variant is a data-only change (covered
	// by TestAddingROCmVariantIsDataOnly, not by a shipped image).
	TargetLinuxROCM HardwareTarget = "linux-rocm"
)

// SupportedHardwareTargets is the exhaustive set every embedded engine must
// classify. A target added here must be given an explicit supported or
// unsupported entry for every engine below (TestEngineVariantsClassifyEveryTarget).
var SupportedHardwareTargets = []HardwareTarget{
	TargetLinuxNVIDIA,
	TargetLinuxCPU,
	TargetDarwinCPU,
}

// ComposeVariant is one engine's compose data for one hardware target.
//
// ComposeFile is the embedded compose YAML body (the build still embeds by
// filename, but callers select by target, not by compile-time tag). Devices and
// Env carry target-specific pass-through data such as ROCm's /dev/kfd and
// /dev/dri; the migration in #1367 is behaviour-preserving, so the current
// entries leave them empty and no consumer injects them yet.
//
// A target an engine cannot run on is written explicitly as Unsupported with a
// Reason. That is what makes "no variant for this hardware" reportable instead
// of a silent gap; an absent map key is a bug, not a policy.
type ComposeVariant struct {
	ComposeFile string
	Devices     []string
	Env         map[string]string
	Unsupported bool
	Reason      string
}

// EngineVariantTable is the shape of the per-engine variant data, named so the
// data-only ROCm fixture test can build a table without mutating the registry.
type EngineVariantTable map[string]map[HardwareTarget]ComposeVariant

// The Linux base and CPU/arm64 compose templates are embedded in
// compose_variants_other.go and compose_variants_darwin.go. Those files are no
// longer build-tagged: they are plain embed sources, and this table is what
// selects a target at runtime.

const cudaOnlyReason = "requires an NVIDIA GPU (CUDA-only image and/or mandatory nvidia runtime)"

// EngineVariants is the single per-hardware engine table. It replaces
// compose_variants_{other,darwin}.go's build-tagged embeds and the
// darwinCapableServices/linuxOnlyServices maps.
//
// Every ServiceMap engine classifies every SupportedHardwareTargets entry.
// "Supported" needs a ComposeFile; "not advertised here" is an explicit
// Unsupported entry with a Reason.
var EngineVariants = EngineVariantTable{
	"ollama": {
		TargetLinuxNVIDIA: {ComposeFile: ollamaNVIDIACompose},
		TargetLinuxCPU:    {ComposeFile: ollamaCPUCompose},
		TargetDarwinCPU:   {ComposeFile: ollamaCPUCompose},
	},
	"llamacpp": {
		TargetLinuxNVIDIA: {ComposeFile: llamacppNVIDIACompose},
		TargetLinuxCPU:    {ComposeFile: llamacppCPUCompose},
		TargetDarwinCPU:   {ComposeFile: llamacppCPUCompose},
	},
	// Engines with no GPU reservation are advertised on every target; their
	// images are not CUDA-only even where they are amd64-only on Apple Silicon.
	"transcribe": {
		TargetLinuxNVIDIA: {ComposeFile: TranscribeCompose},
		TargetLinuxCPU:    {ComposeFile: TranscribeCompose},
		TargetDarwinCPU:   {ComposeFile: TranscribeCompose},
	},
	"kokoro": {
		TargetLinuxNVIDIA: {ComposeFile: KokoroCompose},
		TargetLinuxCPU:    {ComposeFile: KokoroCompose},
		TargetDarwinCPU:   {ComposeFile: KokoroCompose},
	},
	"tei": {
		TargetLinuxNVIDIA: {ComposeFile: TEICompose},
		TargetLinuxCPU:    {ComposeFile: TEICompose},
		TargetDarwinCPU:   {ComposeFile: TEICompose},
	},
	"extraction": {
		TargetLinuxNVIDIA: {ComposeFile: ExtractionCompose},
		TargetLinuxCPU:    {ComposeFile: ExtractionCompose},
		TargetDarwinCPU:   {ComposeFile: ExtractionCompose},
	},
	// sanoTTS is a CPU-only engine: its compose carries no NVIDIA reservation
	// and defaults CIS_DEVICE=cpu, so it runs on every target.
	"sanotts": {
		TargetLinuxNVIDIA: {ComposeFile: SanottsCompose},
		TargetLinuxCPU:    {ComposeFile: SanottsCompose},
		TargetDarwinCPU:   {ComposeFile: SanottsCompose},
	},
	// CUDA-only engines: explicit unsupported entries replace the old
	// linuxOnlyServices membership.
	"vllm": {
		TargetLinuxNVIDIA: {ComposeFile: VLLMCompose},
		TargetLinuxCPU:    {Unsupported: true, Reason: cudaOnlyReason},
		TargetDarwinCPU:   {Unsupported: true, Reason: cudaOnlyReason},
	},
	"sglang": {
		TargetLinuxNVIDIA: {ComposeFile: SGLangCompose},
		TargetLinuxCPU:    {Unsupported: true, Reason: cudaOnlyReason},
		TargetDarwinCPU:   {Unsupported: true, Reason: cudaOnlyReason},
	},
	"bonsai": {
		TargetLinuxNVIDIA: {ComposeFile: BonsaiCompose},
		TargetLinuxCPU:    {Unsupported: true, Reason: cudaOnlyReason},
		TargetDarwinCPU:   {Unsupported: true, Reason: cudaOnlyReason},
	},
	"llamampere": {
		TargetLinuxNVIDIA: {ComposeFile: LlamAmpereCompose},
		TargetLinuxCPU:    {Unsupported: true, Reason: cudaOnlyReason},
		TargetDarwinCPU:   {Unsupported: true, Reason: cudaOnlyReason},
	},
	"basalt": {
		TargetLinuxNVIDIA: {ComposeFile: BasaltCompose},
		TargetLinuxCPU:    {Unsupported: true, Reason: cudaOnlyReason},
		TargetDarwinCPU:   {Unsupported: true, Reason: cudaOnlyReason},
	},
	"diffusers": {
		TargetLinuxNVIDIA: {ComposeFile: DiffusersCompose},
		TargetLinuxCPU:    {Unsupported: true, Reason: cudaOnlyReason},
		TargetDarwinCPU:   {Unsupported: true, Reason: cudaOnlyReason},
	},
	"unlimited-ocr": {
		TargetLinuxNVIDIA: {ComposeFile: UnlimitedOCRCompose},
		TargetLinuxCPU:    {Unsupported: true, Reason: cudaOnlyReason},
		TargetDarwinCPU:   {Unsupported: true, Reason: cudaOnlyReason},
	},
	"omnivoice": {
		TargetLinuxNVIDIA: {ComposeFile: OmniVoiceCompose},
		TargetLinuxCPU:    {Unsupported: true, Reason: cudaOnlyReason},
		TargetDarwinCPU:   {Unsupported: true, Reason: cudaOnlyReason},
	},
	"granite-docling": {
		TargetLinuxNVIDIA: {ComposeFile: GraniteDoclingCompose},
		TargetLinuxCPU:    {Unsupported: true, Reason: cudaOnlyReason},
		TargetDarwinCPU:   {Unsupported: true, Reason: cudaOnlyReason},
	},
}

// variantFor is the pure table lookup, split from VariantFor so the ROCm
// data-only fixture can select from a cloned table without touching the
// registry.
func variantFor(table EngineVariantTable, name string, target HardwareTarget) (ComposeVariant, bool) {
	variants, ok := table[name]
	if !ok {
		return ComposeVariant{}, false
	}
	v, ok := variants[target]
	return v, ok
}

// VariantFor returns the embedded variant for name on target. ok is false only
// when the engine is not in the table at all; a declared-but-unsupported
// target returns ok=true with Unsupported set.
func VariantFor(name string, target HardwareTarget) (ComposeVariant, bool) {
	return variantFor(EngineVariants, name, target)
}

// ComposeForTarget returns the compose YAML an engine uses on target. ok is
// false when the engine has no usable variant there (unknown engine, absent
// entry or an explicit Unsupported).
func ComposeForTarget(name string, target HardwareTarget) (string, bool) {
	v, ok := VariantFor(name, target)
	if !ok || v.Unsupported || v.ComposeFile == "" {
		return "", false
	}
	return v.ComposeFile, true
}

// VariantSupported reports whether name can be advertised and started on
// target. Custom/non-embedded services are not in the table and therefore
// report false; callers that handle operator-defined modules must check
// membership separately (as CUDAStartRefusal does).
func VariantSupported(name string, target HardwareTarget) bool {
	_, ok := ComposeForTarget(name, target)
	return ok
}

// MissingComposeVariant is one manifest engine that has no usable variant for
// the node's detected hardware target.
type MissingComposeVariant struct {
	Engine string
	Target HardwareTarget
	Reason string
}

// MissingComposeVariants reports the known embedded engines among names that
// cannot run on target, sorted by engine name. Engines absent from the table
// (operator modules, native services) are ignored: they do not use an embedded
// compose variant. An engine present in the table but lacking the target key is
// reported as an implicit gap rather than silently skipped.
func MissingComposeVariants(target HardwareTarget, names []string) []MissingComposeVariant {
	seen := make(map[string]bool, len(names))
	missing := make([]MissingComposeVariant, 0)
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		variants, known := EngineVariants[name]
		if !known {
			continue
		}
		v, declared := variants[target]
		if declared && !v.Unsupported {
			continue
		}
		reason := v.Reason
		if !declared {
			reason = "no variant declared for this target"
		}
		missing = append(missing, MissingComposeVariant{Engine: name, Target: target, Reason: reason})
	}
	sort.Slice(missing, func(i, j int) bool { return missing[i].Engine < missing[j].Engine })
	return missing
}

// DetectHardwareTarget resolves the node's hardware target from a GOOS and the
// existing bounded NVIDIA probe (no new probing). known reports whether the
// evidence was conclusive: an unavailable/failed probe is treated as the
// NVIDIA default because that preserves the existing "attempt unless absence is
// proven" policy, and doctor renders it as an assumption.
func DetectHardwareTarget(goos string, gpuCount func() int) (target HardwareTarget, known bool) {
	switch goos {
	case "darwin":
		return TargetDarwinCPU, true
	case "linux":
		if gpuCount == nil {
			return TargetLinuxNVIDIA, false
		}
		switch count := gpuCount(); {
		case count < 0:
			return TargetLinuxNVIDIA, false
		case count == 0:
			return TargetLinuxCPU, true
		default:
			return TargetLinuxNVIDIA, true
		}
	default:
		// No dedicated target is defined yet for other GOOSes; the embedded
		// templates are Linux-container definitions, so the NVIDIA default is
		// the least surprising fallback and matches the static inventory.
		return TargetLinuxNVIDIA, false
	}
}

// targetForGOOS is the static build-inventory target used by CLI help. Linux
// hardware policy (CPU vs NVIDIA) is applied later by AvailableServicesForHost,
// because a GPU can appear or disappear between materialization and start.
func targetForGOOS(goos string) HardwareTarget {
	if goos == "darwin" {
		return TargetDarwinCPU
	}
	return TargetLinuxNVIDIA
}
