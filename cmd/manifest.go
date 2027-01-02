// cmd/manifest.go
package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/compose"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// Service defines a single managed service.
type Service struct {
	Name        string `yaml:"name"`
	Type        string `yaml:"type,omitempty"`         // "native" or "docker" (default: auto-detect)
	ComposeFile string `yaml:"compose_file,omitempty"` // For docker services
	Port        int    `yaml:"port,omitempty"`         // For native services
	// DesiredStatus is the operator-assigned run-state for boot. Empty means the
	// service is started on boot (the historical behavior). "stopped" makes a
	// remote MODULE_SET "stopped" DURABLE: the service stays installed but the
	// boot paths (citadel run / citadel work) SKIP composing it up, so a stop
	// survives a reboot instead of silently coming back. This is a per-service
	// marker; it is NOT the same as uninstalling (which removes the service).
	DesiredStatus string `yaml:"desired_status,omitempty"`
	// EvictedByJob is a durable marker set when a job-scoped GPU reservation
	// (citadel-cli#832, internal/jobs.ServiceHandler.Reserve) stopped this
	// service to free VRAM. Non-empty means DesiredStatus=="stopped" exists
	// BECAUSE that reservation evicted it, so Release(jobID) — or a worker-
	// startup reconcile, if the reserving process crashed — should restart it.
	// Distinct from a plain #577 preemptForVRAM eviction, which stops peers
	// WITHOUT tagging them (sticky forever until an explicit SERVICE_START).
	// This struct never WRITES the field (internal/jobs owns that, via its own
	// yaml.Node-surgery setter to avoid a jobs->cmd import), but it must be
	// modeled here so any cmd-package manifest rewrite (writeManifest does a
	// full struct round-trip) does not silently drop it — see #832's PR
	// description for why that failure mode is the one that matters most.
	EvictedByJob string `yaml:"evicted_by_job,omitempty"`
	// EvictedPriorStatus records this service's DesiredStatus value immediately
	// before a reservation (above) evicted it, so Release restores that exact
	// prior durable intent instead of unconditionally clearing it — e.g. a
	// service an operator had already marked "stopped" (whose compose-down
	// then failed, leaving it still running and a preemption candidate) must
	// not be silently flipped to start-on-boot by an unrelated reservation.
	EvictedPriorStatus string `yaml:"evicted_prior_status,omitempty"`
	// EvictedModels/EvictedUntil accompany the #832 tags (citadel-cli#2368):
	// they tell this node's mesh client ports which model is held and, when the
	// job declared a deadline, until when. Modeled for the same field-drop reason
	// as the tags above.
	EvictedModels []string `yaml:"evicted_models,omitempty"`
	EvictedUntil  string   `yaml:"evicted_until,omitempty"`
	// Bind is the aceteam-ai/citadel-cli#1023 per-service host-bind escape hatch
	// for the no-auth inference engines that aceteam-ai/aceteam#9523 defaulted to
	// loopback (vllm/llamacpp/bonsai/unlimited-ocr/sglang, plus ollama which
	// defaults to all-interfaces). "all" (or "0.0.0.0") opts the engine into an
	// all-interfaces (0.0.0.0) host publish; "loopback" (or "127.0.0.1") pins it
	// to localhost-only. Empty/absent => the compose default applies (loopback for
	// all engines, including ollama). Only services.BindEnvVarName
	// hatch-capable engines honor it; it is injected as CITADEL_<SVC>_BIND at
	// `docker compose up` via services.BindEnv. See services/bind.go.
	Bind string `yaml:"bind,omitempty"`
	// OllamaMaxLoadedModels is the aceteam-ai/citadel-cli#1209 per-service policy
	// for the embedded ollama engine: the max number of models ollama keeps
	// resident at once (OLLAMA_MAX_LOADED_MODELS). Set it to 1 for a
	// one-resident-model policy on a memory-tight node. A *int so nil (unset) is
	// distinguishable from an explicit 0 (ollama's "auto/default"); nil => an
	// explicit empty compose-process value and the engine's default applies. Only the ollama service honors it;
	// it is injected as OLLAMA_MAX_LOADED_MODELS at `docker compose up` via
	// services.OllamaMaxLoadedModelsComposeEnv. See services/ollama_policy.go. Modeled
	// here (and in internal/jobs' two manifest structs) so a cmd-package manifest
	// rewrite does not silently drop it -- the #528/#850 field-drop failure mode.
	OllamaMaxLoadedModels *int `yaml:"ollama_max_loaded_models,omitempty"`
	// OllamaKeepAlive (aceteam-ai/citadel-cli#1560) is the default model
	// keep_alive for the embedded ollama engine: "-1" or a positive Go duration
	// ("30m", "24h"). Injected as OLLAMA_KEEP_ALIVE via
	// services.OllamaKeepAliveComposeEnv; nil => explicit empty (engine default).
	// OllamaPreload lists models loaded once (with that keep_alive) after ollama
	// starts. Both are modeled in internal/jobs' manifest structs too (#528/#850).
	OllamaKeepAlive *string  `yaml:"ollama_keep_alive,omitempty"`
	OllamaPreload   []string `yaml:"ollama_preload,omitempty"`
	// Threads is the aceteam-ai/citadel-cli#1269 per-service CPU thread opt-in for
	// the embedded tei embedding service: the MKL/OMP/RAYON thread count injected
	// as CITADEL_TEI_NUM_THREADS at `docker compose up`. A *int so nil (unset,
	// the default) is distinguishable from an explicit 0. nil => not injected, so
	// the compose default (1) applies -- the only combination proven stable on
	// cpu-1.6 (aceteam-ai/citadel-services#14). An explicit 0 => "auto"
	// (services.TEICPUThreads = cores minus a small headroom); a positive value
	// is used verbatim. Irrelevant on the GPU image (threads are a CPU-path
	// knob). Only the tei service honors it; injected via services.TEIComposeEnv.
	// Modeled here (and in internal/jobs' two manifest structs) so a cmd-package
	// manifest rewrite does not silently drop it -- the #528/#850 field-drop
	// failure mode.
	Threads *int `yaml:"threads,omitempty"`
	// ExtraArgs (aceteam-ai/citadel-cli#2200) are extra llama-server flags for
	// the embedded llamacpp and bonsai engines, one argument per list entry
	// (e.g. ["--jinja", "-c", "65536", "-ot", "per_layer_token_embd=CPU"]).
	// services.ValidateExtraArgs owns the allowlist; a refused flag fails the
	// start naming the flag. Injected as CITADEL_<SVC>_EXTRA_ARGS at `docker
	// compose up` via services.ExtraArgsComposeEnv. Modeled here (and in
	// internal/jobs' two manifest structs) so a manifest rewrite does not
	// silently drop it -- the #528/#850 field-drop failure mode.
	ExtraArgs []string `yaml:"extra_args,omitempty"`
	// MemoryLimit (aceteam-ai/citadel-cli#2171) caps the engine container's RAM
	// with no swap, for the llama-server engines (for example "20g").
	// services.ParseMemoryLimit owns the accepted form; a refused value fails
	// the start. Injected as CITADEL_<SVC>_MEM_LIMIT at `docker compose up` via
	// services.MemoryLimitComposeEnv. Modeled here (and in internal/jobs' two
	// manifest structs) for the #528/#850 field-drop reason.
	MemoryLimit string `yaml:"memory_limit,omitempty"`
	// IdleUnloadAfter (citadel-cli#2884) stops this service once it has been
	// confirmed idle for this long (a duration such as "15m"), freeing its
	// VRAM; the next request swaps it back in through model hotswap.
	// status.ParseIdleUnloadAfter owns the accepted form; a pinned service is
	// never unloaded. Modeled here (and in internal/jobs' two manifest
	// structs) for the #528/#850 field-drop reason.
	IdleUnloadAfter string `yaml:"idle_unload_after,omitempty"`
	// GPU is the optional per-service GPU arbitration block (vram_mb,
	// priority, preemptible); see status.GPURequirement. Read by
	// internal/jobs' admission before a start. Modeled here (and in
	// internal/jobs' two manifest structs) so a manifest rewrite does not drop
	// it.
	GPU *status.GPURequirement `yaml:"gpu,omitempty"`
	// PreemptedBy / PreemptReason record that GPU admission stopped this
	// service to make room for a higher-priority one. They are written by
	// internal/jobs and are deliberately separate from DesiredStatus: a
	// preempted service still wants to run, so it is restarted when its
	// preemptor stops, while an operator stop (desired_status: stopped) is
	// never undone. Boot paths skip a service whose preemptor is still
	// installed and not operator-stopped (servicePreemptionHeld).
	PreemptedBy   string `yaml:"preempted_by,omitempty"`
	PreemptReason string `yaml:"preempt_reason,omitempty"`
}

// servicePreemptionHeld reports whether boot and health paths must leave s
// down because GPU admission preempted it for a service that is still
// installed and not operator-stopped. A marker naming a service that is gone
// or desired-stopped is stale: the GPU it was holding is free, so s starts as
// usual (and a successful start clears the marker).
func servicePreemptionHeld(manifest *CitadelManifest, s Service) (string, bool) {
	by := strings.TrimSpace(s.PreemptedBy)
	if by == "" || manifest == nil {
		return "", false
	}
	for _, other := range manifest.Services {
		if other.Name == by {
			return by, !serviceStartDisabled(other)
		}
	}
	return "", false
}

// refreshManifestService re-reads the manifest in configDir and returns it
// with service's current entry. Loops that start services one by one use it
// so a service an earlier start in the same pass preempted (or an operator
// stopped meanwhile) is judged by its current markers. On a read error, or
// when the service is gone from the manifest, the inputs are returned as-is.
func refreshManifestService(configDir string, manifest *CitadelManifest, service Service) (*CitadelManifest, Service) {
	if configDir == "" {
		return manifest, service
	}
	fresh, err := readManifestAt(configDir)
	if err != nil {
		return manifest, service
	}
	for _, s := range fresh.Services {
		if s.Name == service.Name {
			return fresh, s
		}
	}
	return manifest, service
}

// ExternalUnit is one host systemd unit in the node's evictable_external_units
// allowlist (citadel-cli#2368). The evicted_* fields are written by
// internal/jobs' reservation machinery via yaml.Node surgery; they are modeled
// here only so a cmd-package full-struct manifest rewrite cannot silently drop
// the durable hold (the #528/#850 field-drop failure mode).
type ExternalUnit struct {
	Unit          string   `yaml:"unit"`
	EvictedByJob  string   `yaml:"evicted_by_job,omitempty"`
	EvictedModels []string `yaml:"evicted_models,omitempty"`
	EvictedUntil  string   `yaml:"evicted_until,omitempty"`
}

// serviceStartDisabled reports whether a service is marked "stopped" and must be
// SKIPPED by the boot-time service-start paths (runAllServices in cmd/run.go and
// startManagedServices in cmd/work.go). This is the single predicate both boot
// paths consult so a remote-assigned "stopped" state is honored consistently and
// does not restart on reboot.
func serviceStartDisabled(s Service) bool {
	return strings.EqualFold(strings.TrimSpace(s.DesiredStatus), "stopped")
}

// ManifestCapabilities defines the optional capabilities section in citadel.yaml.
// If not declared, capabilities are auto-detected at startup.
type ManifestCapabilities struct {
	GPUs    []ManifestGPU `yaml:"gpus,omitempty"`
	Engines []string      `yaml:"engines,omitempty"` // inference engines: vllm, sglang, ollama, llamacpp
}

// ManifestGPU describes a GPU declared in the manifest.
type ManifestGPU struct {
	Name   string `yaml:"name"`              // e.g. "NVIDIA GeForce RTX 3090"
	VRAMMb int    `yaml:"vram_mb,omitempty"` // e.g. 24576
	Count  int    `yaml:"count,omitempty"`   // defaults to 1
}

// CitadelManifest defines the structure of the citadel.yaml file.
type CitadelManifest struct {
	Node struct {
		Name  string   `yaml:"name"`
		Tags  []string `yaml:"tags"`
		OrgID string   `yaml:"org_id,omitempty"`
	} `yaml:"node"`
	Services     []Service             `yaml:"services"`
	Capabilities *ManifestCapabilities `yaml:"capabilities,omitempty"`
	// PinnedServices is a node-wide allowlist of service names that must NEVER be
	// preempted (auto-stopped) to make room for another deploy (citadel-cli#577).
	// Everything not listed is preemptible: a SERVICE_START that declares a VRAM
	// budget may durably stop non-pinned services to fit. Empty/absent =>
	// preemption allowed for all services (the default).
	PinnedServices []string `yaml:"pinned_services,omitempty"`
	// EvictableExternalUnits is the explicit allowlist of host-managed systemd
	// units a job-scoped reservation may stop (citadel-cli#2368). Absent units
	// are never touched.
	EvictableExternalUnits []ExternalUnit `yaml:"evictable_external_units,omitempty"`
	// PinnedModels is a node-wide allowlist of cached model/repo ids (the
	// cache-index Entry.Model value -- an HF repo id, or a bare GGUF filename
	// for a backfilled gguf-dir entry) that P5 disk GC (citadel #682 P5,
	// docs/design-cache-ownership.md §10.3.2) must NEVER evict, regardless of
	// LRU/age. This is a NEW, separate axis from PinnedServices, deliberately
	// not reused: a service being VRAM-preemptible (#577) says nothing about
	// whether its on-disk weights are disk-evictable, and vice versa -- see
	// the design doc §3.1 interaction rule ("a service preempted from VRAM
	// keeps its weights on disk"). Matched EXACTLY (trimmed, case-sensitive --
	// HuggingFace repo ids are case-sensitive) against Entry.Model. Empty/
	// absent => every cached entry is GC-eligible (subject to GC's other
	// exemptions: residency, min-age).
	PinnedModels []string `yaml:"pinned_models,omitempty"`
	// DefaultServe opts this node into the "default-serve" appliance-mode
	// reconcile (citadel-cli#628): on a truly blank GPU node (no serving
	// engine installed/running, no model cached), `citadel work` startup
	// auto-serves a VRAM-sized model exactly once, ever. Default OFF (false):
	// a node with no opt-in is byte-identical to one without this feature.
	// This is one of three precedence sources resolveDefaultServe checks
	// (env var > this manifest key > APPLY_DEVICE_CONFIG-pushed persisted
	// value); see cmd/default_serve.go.
	DefaultServe bool `yaml:"default_serve,omitempty"`
	// AgentsProbeUser is the explicit override for WHOSE account the S2
	// vendor-coding-agent probe inspects (aceteam #8993). It is the top tier of
	// agentsprobe.ResolveTargetUserForNode: set it on a multi-user node where the
	// account with `claude`/`codex`/... installed is not the one that ran
	// `citadel init`. Empty/absent => the layered resolver falls through to the
	// node-dir owner, then SUDO_USER, then the process user. A configured name
	// missing from passwd is an honest resolve error (probe reports Unknown), never
	// a silent fallback to another account.
	AgentsProbeUser string `yaml:"agents_probe_user,omitempty"`
	// ModelStore (aceteam-ai/citadel-cli#2203) maps an engine name
	// (services.ModelStoreEngines) to the absolute host directory it serves models from, instead of
	// the Citadel-owned ~/citadel-cache/<engine>. services.ResolveModelStore is
	// the one authority for what a configured path means (refusals, layout,
	// ownership); the compose mount and MODEL_CACHE_PULL both read it. Unset =>
	// the default, unchanged. Modeled here and in internal/jobs' manifest structs
	// so a manifest rewrite does not silently drop it (the #528/#850 failure).
	ModelStore map[string]string `yaml:"model_store,omitempty"`
	// ModelStoreAllowForeignOwner lists engines whose model_store may be owned
	// by another user. Citadel never writes such a store and mounts it read-only.
	ModelStoreAllowForeignOwner []string `yaml:"model_store_allow_foreign_owner,omitempty"`
	// InferenceConcurrency sets how many llm_inference jobs a batching engine
	// (vLLM, llama.cpp with parallel slots) may serve at once, per engine and
	// per model (aceteam-ai/aceteam#16052 C1). Absent => the worker's
	// conservative defaults (worker.defaultBatchedConcurrency). Read once at
	// `citadel work` startup. Mirrored in internal/jobs' manifest struct so an
	// APPLY_DEVICE_CONFIG round-trip keeps it.
	InferenceConcurrency *worker.InferenceConcurrency `yaml:"inference_concurrency,omitempty"`
}

// manifestInferenceConcurrency returns the batched inference limits for a
// manifest, nil-safe like manifestPinnedServices.
func manifestInferenceConcurrency(m *CitadelManifest) *worker.InferenceConcurrency {
	if m == nil {
		return nil
	}
	return m.InferenceConcurrency
}

// manifestPinnedServices returns the pinned_services allowlist for a manifest,
// nil-safe so heartbeat/collector wiring can pass a possibly-nil manifest
// (citadel-cli#577).
func manifestPinnedServices(m *CitadelManifest) []string {
	if m == nil {
		return nil
	}
	return m.PinnedServices
}

// manifestPinnedModels returns the pinned_models allowlist for a manifest,
// nil-safe like manifestPinnedServices above (citadel #682 P5).
func manifestPinnedModels(m *CitadelManifest) []string {
	if m == nil {
		return nil
	}
	return m.PinnedModels
}

// findAndReadManifest locates and parses the node's manifest file.
// It exclusively uses the global config file as the single source of truth for
// locating the node's configuration directory. This ensures consistent behavior
// regardless of the current working directory.
//
// EXCEPTION (citadel#853): when --node-dir/CITADEL_NODE_DIR is set
// (resolveNodeDirOverride), the global config indirection is bypassed
// entirely and citadel.yaml is read directly from the override directory. See
// cmd/nodedir.go for why this exists and its exact scope.
func findAndReadManifest() (*CitadelManifest, string, error) {
	configDir, source, err := resolveNodeConfigDirReadOnly()
	if err != nil {
		return nil, "", err
	}
	if source == nodeDirDefault {
		return nil, "", fmt.Errorf("global config not found at %s. Please run 'citadel init'", filepath.Join(platform.ConfigDir(), "config.yaml"))
	}
	if source == nodeDirOverride {
		return readManifestFromDir(configDir)
	}
	manifestPath := filepath.Join(configDir, "citadel.yaml")

	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", fmt.Errorf("manifest not found at %s. Run 'citadel init' to regenerate the configuration", manifestPath)
		}
		return nil, "", fmt.Errorf("could not read manifest from global path %s: %w", manifestPath, err)
	}

	var manifest CitadelManifest
	if err := yaml.Unmarshal(manifestData, &manifest); err != nil {
		return nil, "", fmt.Errorf("could not parse manifest from global path %s: %w", manifestPath, err)
	}

	// Return the manifest and the absolute path to its directory.
	return &manifest, configDir, nil
}

// readManifestFromDir loads citadel.yaml directly from configDir, bypassing the
// global config.yaml indirection entirely. This is the --node-dir/
// CITADEL_NODE_DIR override path (citadel#853): a caller that wants to target
// an explicit node directory without depending on $HOME or platform.ConfigDir()
// gets EXACTLY that directory, with no fallback behavior layered on top.
func readManifestFromDir(configDir string) (*CitadelManifest, string, error) {
	manifestPath := filepath.Join(configDir, "citadel.yaml")
	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, "", fmt.Errorf("manifest not found at %s (--node-dir/CITADEL_NODE_DIR override). Run 'citadel init' there, or drop the override to use the default location", manifestPath)
		}
		return nil, "", fmt.Errorf("could not read manifest from %s: %w", manifestPath, err)
	}

	var manifest CitadelManifest
	if err := yaml.Unmarshal(manifestData, &manifest); err != nil {
		return nil, "", fmt.Errorf("could not parse manifest from %s: %w", manifestPath, err)
	}
	return &manifest, configDir, nil
}

// readManifestAt is for transactions that already captured and locked their
// node directory. It must not consult the mutable global pointer again.
func readManifestAt(configDir string) (*CitadelManifest, error) {
	path := filepath.Join(configDir, "citadel.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest %s: %w", path, err)
	}
	var manifest CitadelManifest
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	return &manifest, nil
}

type nodeDirSource uint8

const (
	nodeDirDefault nodeDirSource = iota
	nodeDirPointer
	nodeDirOverride
)

// Resolve the canonical node dir without reading or rewriting citadel.yaml.
// A configured pointer owns the node even when its manifest is missing or
// malformed; callers must never silently fall back to ~/citadel-node then.
func resolveNodeConfigDirReadOnly() (string, nodeDirSource, error) {
	if override := resolveNodeDirOverride(); override != "" {
		dir, err := filepath.Abs(override)
		if err != nil {
			return "", nodeDirOverride, err
		}
		return filepath.Clean(dir), nodeDirOverride, nil
	}
	globalPath := filepath.Join(platform.ConfigDir(), "config.yaml")
	info, err := os.Lstat(globalPath)
	if err == nil {
		if !info.Mode().IsRegular() {
			return "", nodeDirPointer, fmt.Errorf("global config %s is not a regular file", globalPath)
		}
		data, readErr := os.ReadFile(globalPath)
		if readErr != nil {
			return "", nodeDirPointer, fmt.Errorf("read global config %s: %w", globalPath, readErr)
		}
		var config struct {
			NodeConfigDir string `yaml:"node_config_dir"`
		}
		if parseErr := yaml.Unmarshal(data, &config); parseErr != nil {
			return "", nodeDirPointer, fmt.Errorf("parse global config %s: %w", globalPath, parseErr)
		}
		dir := strings.TrimSpace(config.NodeConfigDir)
		if dir == "" || !filepath.IsAbs(dir) {
			return "", nodeDirPointer, fmt.Errorf("global config %s has missing or non-absolute node_config_dir", globalPath)
		}
		return filepath.Clean(dir), nodeDirPointer, nil
	}
	if !os.IsNotExist(err) {
		return "", nodeDirPointer, fmt.Errorf("inspect global config %s: %w", globalPath, err)
	}
	home, err := platform.HomeDir("")
	if err != nil {
		return "", nodeDirDefault, err
	}
	return filepath.Join(home, "citadel-node"), nodeDirDefault, nil
}

// findOrCreateManifest returns the manifest if it exists, or creates a bootstrap
// configuration if no global node pointer exists. This enables a fresh
// `citadel run` to work without `citadel init`, but never changes the node
// identity when a configured manifest is missing or damaged.
//
// EXCEPTION (citadel#853): when --node-dir/CITADEL_NODE_DIR is set, a missing
// manifest is bootstrapped AT the override directory instead of
// $HOME/citadel-node, and the machine-wide global config.yaml is left
// untouched -- an override is a one-off target (a test, an agent's isolated
// probe), not a new permanent default for every future un-overridden
// invocation on this machine.
func findOrCreateManifest() (*CitadelManifest, string, error) {
	// Explicit overrides do not read or write the machine-global pointer.
	if resolveNodeDirOverride() != "" {
		configDir, source, err := resolveNodeConfigDirReadOnly()
		if err != nil {
			return nil, "", err
		}
		return findOrCreateManifestLockedAt(configDir, source)
	}
	var manifest *CitadelManifest
	var configDir string
	err := withNodePointerLock(filepath.Join(platform.ConfigDir(), "config.yaml"), func() error {
		var source nodeDirSource
		var resolveErr error
		configDir, source, resolveErr = resolveNodeConfigDirReadOnly()
		if resolveErr != nil {
			return resolveErr
		}
		manifest, _, resolveErr = findOrCreateManifestLockedAt(configDir, source)
		return resolveErr
	})
	return manifest, configDir, err
}

// The caller holds the global pointer lock when source is not an override.
// All manifest and compose paths are derived from the captured directory,
// never from a second lookup that could silently target a different node.
func findOrCreateManifestLockedAt(configDir string, source nodeDirSource) (*CitadelManifest, string, error) {
	servicesDir := filepath.Join(configDir, "services")
	manifestPath := filepath.Join(configDir, "citadel.yaml")
	if data, readErr := os.ReadFile(manifestPath); readErr == nil {
		var manifest CitadelManifest
		if parseErr := yaml.Unmarshal(data, &manifest); parseErr != nil {
			return nil, "", fmt.Errorf("parse manifest %s: %w", manifestPath, parseErr)
		}
		if source == nodeDirDefault {
			if err := writeGlobalConfigFileLocked(filepath.Join(platform.ConfigDir(), "config.yaml"), configDir); err != nil {
				return nil, "", err
			}
		}
		return &manifest, configDir, nil
	} else if !os.IsNotExist(readErr) {
		return nil, "", fmt.Errorf("read manifest %s: %w", manifestPath, readErr)
	}
	if source == nodeDirPointer {
		return nil, "", fmt.Errorf("configured node manifest missing at %s; refusing to bootstrap a different node", manifestPath)
	}

	// Create directories
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		return nil, "", fmt.Errorf("failed to create config directory: %w", err)
	}

	// Get hostname for node name
	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "citadel-node"
	}

	// Create minimal manifest
	manifest := &CitadelManifest{
		Node: struct {
			Name  string   `yaml:"name"`
			Tags  []string `yaml:"tags"`
			OrgID string   `yaml:"org_id,omitempty"`
		}{
			Name: hostname,
			Tags: []string{},
		},
		Services: []Service{},
	}

	// Write manifest
	if err := writeManifest(manifestPath, manifest); err != nil {
		return nil, "", err
	}

	// Only point the machine-wide global config at this dir when there is no
	// override active -- see the function doc comment above.
	if source == nodeDirDefault {
		if err := writeGlobalConfigFileLocked(filepath.Join(platform.ConfigDir(), "config.yaml"), configDir); err != nil {
			return nil, "", err
		}
	}

	fmt.Printf("✅ Created new configuration at %s\n", configDir)
	return manifest, configDir, nil
}

// writeManifest writes the manifest to disk.
func writeManifest(path string, manifest *CitadelManifest) error {
	yamlData, err := yaml.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}
	if err := os.WriteFile(path, yamlData, 0600); err != nil {
		return fmt.Errorf("failed to write manifest: %w", err)
	}
	return nil
}

// writeGlobalConfig sets the node_config_dir pointer in the global config file,
// PRESERVING any other keys already present (hostname/original_hostname written
// by saveHostnameToConfig, a legacy aceteam_api_key). It previously clobbered
// the whole file with just node_config_dir, which silently wiped the hostname
// and broke getSavedHostname re-run stability once init/login started writing
// both (citadel-cli#1080).
func writeGlobalConfig(nodeConfigDir string) error {
	return writeGlobalConfigFile(filepath.Join(platform.ConfigDir(), "config.yaml"), nodeConfigDir)
}

// writeGlobalConfigFile is the pure, path-parameterized core of
// writeGlobalConfig (and createGlobalConfig), split out so a test can point it
// at a temp file instead of platform.ConfigDir() -- mirroring
// clearDeviceFieldsPreservingNodeConfigDir. It merges node_config_dir into any
// existing config map rather than overwriting the file.
func writeGlobalConfigFile(globalConfigFile, nodeConfigDir string) error {
	return withNodePointerLock(globalConfigFile, func() error {
		return writeGlobalConfigFileLocked(globalConfigFile, nodeConfigDir)
	})
}

// Caller already holds the global pointer lock. Keep this private so pointer
// writers outside a captured node transaction cannot bypass serialization.
func writeGlobalConfigFileLocked(globalConfigFile, nodeConfigDir string) error {
	globalConfigDir := filepath.Dir(globalConfigFile)
	if err := os.MkdirAll(globalConfigDir, 0755); err != nil {
		return fmt.Errorf("failed to create global config directory %s: %w", globalConfigDir, err)
	}

	var config map[string]interface{}
	if data, err := os.ReadFile(globalConfigFile); err == nil {
		if unmarshalErr := yaml.Unmarshal(data, &config); unmarshalErr != nil {
			config = nil
		}
	}
	if config == nil {
		config = make(map[string]interface{})
	}
	config["node_config_dir"] = nodeConfigDir

	newData, err := yaml.Marshal(config)
	if err != nil {
		return fmt.Errorf("failed to marshal global config: %w", err)
	}
	if err := os.WriteFile(globalConfigFile, newData, 0600); err != nil {
		return fmt.Errorf("failed to write global config file %s: %w", globalConfigFile, err)
	}
	return nil
}

// hasService checks if a service is already in the manifest.
func hasService(manifest *CitadelManifest, serviceName string) bool {
	for _, s := range manifest.Services {
		if s.Name == serviceName {
			return true
		}
	}
	return false
}

// addServiceToManifest adds a service to the manifest and writes it to disk,
// honoring the hardcoded capability-tag map for embedded/catalog services.
func addServiceToManifest(configDir, serviceName string) error {
	return addServiceToManifestWithTags(configDir, serviceName, nil)
}

// addServiceToManifestWithTags adds a service to the manifest and writes it to
// disk. In addition to the hardcoded capability-tag map (back-compat for
// embedded/catalog services), it merges any module-declared routing tags
// (service.yaml's node_tags) into Node.Tags, so third-party engines become
// routable without a CLI change. Tags are deduped via containsTag.
func addServiceToManifestWithTags(configDir, serviceName string, nodeTags []string) error {
	manifestPath := filepath.Join(configDir, "citadel.yaml")

	// Read existing manifest
	manifest, err := readManifestAt(configDir)
	if err != nil {
		return fmt.Errorf("failed to read manifest: %w", err)
	}

	// Check if already exists
	if hasService(manifest, serviceName) {
		return nil // Already present
	}

	// Add new service
	manifest.Services = append(manifest.Services, Service{
		Name:        serviceName,
		ComposeFile: filepath.Join("./services", serviceName+".yml"),
	})

	// Auto-add capability tags for specific embedded/catalog services (back-compat).
	serviceTags := map[string][]string{
		"extraction": {"extraction:gliner2", "model:gliner2-base-v1"},
	}
	if tags, ok := serviceTags[serviceName]; ok {
		for _, tag := range tags {
			if !containsTag(manifest.Node.Tags, tag) {
				manifest.Node.Tags = append(manifest.Node.Tags, tag)
			}
		}
	}

	// Merge module-declared routing tags (service.yaml node_tags).
	for _, tag := range nodeTags {
		if tag != "" && !containsTag(manifest.Node.Tags, tag) {
			manifest.Node.Tags = append(manifest.Node.Tags, tag)
		}
	}

	// Write back
	return writeManifest(manifestPath, manifest)
}

// removeServiceFromManifest removes a service from the node manifest by name and
// writes it back. It is the de-registration half of an uninstall (the compose
// teardown + lockfile/lock-file cleanup are the caller's responsibility). It is
// idempotent: removing a service that is not present rewrites the manifest
// unchanged and returns nil, so a re-run of an uninstall converges cleanly.
func removeServiceFromManifest(configDir, serviceName string) error {
	manifestPath := filepath.Join(configDir, "citadel.yaml")
	manifest, err := readManifestAt(configDir)
	if err != nil {
		return fmt.Errorf("failed to read manifest: %w", err)
	}
	kept := make([]Service, 0, len(manifest.Services))
	for _, s := range manifest.Services {
		if s.Name == serviceName {
			continue
		}
		kept = append(kept, s)
	}
	manifest.Services = kept

	// Symmetric tag cleanup (#514). Install adds a module's node_tags to
	// Node.Tags (addServiceToManifestWithTags), but uninstall historically left
	// them behind, so a node kept advertising a capability tag (e.g. `meeting`)
	// for a module it no longer runs. Best-effort: strip the removed module's
	// declared node_tags. The capability DETECTOR is the worker's source of truth
	// (it re-derives tags at startup), so this mainly keeps `citadel status` and
	// generic routing honest; a missing catalog manifest just skips the cleanup.
	if mod, mErr := catalog.LoadServiceManifest(serviceName); mErr == nil && len(mod.NodeTags) > 0 {
		manifest.Node.Tags = stripTags(manifest.Node.Tags, mod.NodeTags)
	}
	return writeManifest(manifestPath, manifest)
}

// stripTags returns tags with every entry in remove filtered out, preserving
// order. Pure so the uninstall tag cleanup is unit-testable.
func stripTags(tags, remove []string) []string {
	if len(remove) == 0 {
		return tags
	}
	drop := make(map[string]struct{}, len(remove))
	for _, t := range remove {
		drop[t] = struct{}{}
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if _, ok := drop[t]; ok {
			continue
		}
		out = append(out, t)
	}
	return out
}

// setServiceDesiredStatus sets (or clears, when status is "") the per-service
// boot marker used to make a remote "stopped" durable. Setting "stopped" makes
// the boot-time service-start paths skip the service (serviceStartDisabled);
// clearing it (status == "") restores start-on-boot. Returns an error if the
// service is not present so a caller does not silently no-op on a typo'd name.
func setServiceDesiredStatus(configDir, serviceName, status string) error {
	manifestPath := filepath.Join(configDir, "citadel.yaml")
	manifest, err := readManifestAt(configDir)
	if err != nil {
		return fmt.Errorf("failed to read manifest: %w", err)
	}
	found := false
	for i := range manifest.Services {
		if manifest.Services[i].Name == serviceName {
			manifest.Services[i].DesiredStatus = status
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("service %q not found in manifest", serviceName)
	}
	return writeManifest(manifestPath, manifest)
}

// containsTag checks if a tag is already in the tags slice.
func containsTag(tags []string, tag string) bool {
	for _, t := range tags {
		if t == tag {
			return true
		}
	}
	return false
}

// logComposeSwitch records a host-template switch in the dated log file and
// always echoes it to stderr. Boot, module and control-center starts run under
// systemd, where journald captures stderr; cmd.Log only prints to a console in
// --debug, so a GPU/CPU switch would otherwise be invisible in the journal
// (aceteam-ai/citadel-cli#1545).
func logComposeSwitch(format string, args ...any) {
	Log(format, args...)
	if !debugMode {
		fmt.Fprintf(os.Stderr, "[CITADEL] "+format+"\n", args...)
	}
}

// ensureComposeFile ensures the compose file exists in the services directory.
// If absent, it extracts the host-selected embedded compose. On Linux, known
// Ollama/llama.cpp templates also track CPU/GPU changes on subsequent starts.
//
// citadel#860: under an active --node-dir/CITADEL_NODE_DIR override, the
// materialized file's `container_name: citadel-<serviceName>` line is
// rewritten to the override-namespaced name embeddedContainerName derives
// (citadel-<hash>-<serviceName>), so two override dirs materializing the same
// service never collide on `up`. No override -> content is written/left
// verbatim, byte-identical to pre-#860. This reconciliation runs on EVERY
// call, not just first-write -- see ensureNamespacedContainerNameOnDisk for
// why the "file already exists, leave it alone" fast path below cannot skip
// it.
func ensureComposeFile(configDir, serviceName string) error {
	return ensureComposeFileForHost(configDir, serviceName, runtime.GOOS, platform.NvidiaGPUCountForCompose)
}

func ensureComposeFileForHost(configDir, serviceName, goos string, gpuCount func() int) error {
	servicesDir := filepath.Join(configDir, "services")
	destPath := filepath.Join(servicesDir, serviceName+".yml")

	selection := services.SelectComposeForHost(serviceName, goos, gpuCount)
	content, embedded := selection.Content, selection.Embedded
	if embedded && goos == "linux" && !selection.PreserveExisting {
		if _, err := compose.ReconcileCPUComposeOnDisk(destPath, serviceName, content, resolveNodeDirOverride(), logComposeSwitch); err != nil {
			return fmt.Errorf("reconcile host compose for %q: %w", serviceName, err)
		}
	}

	// Check if file already exists
	if _, err := os.Stat(destPath); err == nil {
		// citadel-cli#1069: on darwin, heal a stale embedded-engine compose that
		// still carries the pre-#1064 nvidia GPU reservation the current darwin
		// template dropped, so `docker compose up` for ollama/llamacpp doesn't
		// keep failing with `could not select device driver "nvidia"`. Runs
		// BEFORE the container-name reconcile so a healed (un-namespaced) rewrite
		// is re-namespaced afterward; a no-op on non-darwin and on hand-edited
		// files (see services.HealStaleGPUReservationOnDisk).
		if err := healStaleGPUReservationOnDisk(destPath, serviceName); err != nil {
			return err
		}
		if err := ensureNamespacedContainerNameOnDisk(destPath, serviceName); err != nil {
			return err
		}
		// Still ensure any build-context aux files exist (idempotent), so a
		// build-based service like bonsai is startable even if its .yml was
		// materialized by an older binary that predated WriteAuxFiles.
		return services.WriteAuxFiles(servicesDir, serviceName)
	}

	// Get content from embedded services
	if !embedded {
		return fmt.Errorf("unknown service: %s", serviceName)
	}

	// citadel#860: namespace container_name under an active override. Only
	// EMBEDDED services (services.ServiceMap, confirmed above) are templated
	// this way -- catalog/third-party modules author their own container_name
	// and are out of scope (see cmd/nodedir.go's package doc). Shares
	// compose.EnsureNamespacedContainerName with the existing-file branch
	// above (not a second ad hoc rewrite) so both paths apply the identical
	// rule.
	if override := resolveNodeDirOverride(); override != "" {
		rewritten, _, err := compose.EnsureNamespacedContainerName(content, serviceName, override)
		if err != nil {
			return fmt.Errorf("namespace container_name for %q under --node-dir override: %w", serviceName, err)
		}
		content = rewritten
	}

	// Ensure services directory exists
	if err := os.MkdirAll(servicesDir, 0755); err != nil {
		return fmt.Errorf("failed to create services directory: %w", err)
	}

	// Write compose file (0600 to protect any sensitive env vars)
	if err := os.WriteFile(destPath, []byte(content), 0600); err != nil {
		return fmt.Errorf("failed to write compose file: %w", err)
	}

	// Materialize any build-context files the service needs (e.g. bonsai's
	// Dockerfile), so `docker compose build` resolves on the node.
	return services.WriteAuxFiles(servicesDir, serviceName)
}

// ensureNamespacedContainerNameOnDisk re-checks (and if needed rewrites) an
// ALREADY-MATERIALIZED embedded compose file's container_name against the
// active --node-dir/CITADEL_NODE_DIR override, if any.
//
// Without this, ensureComposeFile's "the .yml already exists, leave it alone"
// fast path (the common case on any node that has run before) would leave a
// file materialized BEFORE #860 shipped -- or materialized by this same
// binary before an override was ever pointed at this dir -- carrying the
// UNnamespaced `container_name: citadel-<svc>` forever. That's not just a
// cosmetic drift from what embeddedContainerName now returns: a later
// `citadel run`/`module start --node-dir <this dir>` would `up` that stale
// file, and #856's compose "-p" project scoping only makes that "safe and
// loud" (a cross-project container_name conflict) WHEN the real node's
// citadel-<svc> container currently exists. If it's stopped/absent, the `up`
// SUCCEEDS -- silently annexing the real node's global container name under
// the override's compose project. Reconciling on every call closes that gap
// (see compose.EnsureNamespacedContainerName's doc for the exact rule,
// including its loud refusal on a hand-edited or differently-namespaced
// file). A no-op, including the read, when no override is active.
func ensureNamespacedContainerNameOnDisk(destPath, serviceName string) error {
	override := resolveNodeDirOverride()
	if override == "" {
		return nil
	}
	// SCOPE (citadel#860's non-goal): ensureComposeFile is also the
	// materialization choke point for manifest-declared, NON-embedded
	// services (e.g. a catalog-installed module whose .yml already exists on
	// disk) -- serviceIsKnown/knownServiceNames (cmd/run.go) accepts both. A
	// catalog module authors its own container_name; it is not
	// "citadel-<name>" by convention, so probing for that pattern would
	// either false-negative-refuse (the loud error in
	// compose.EnsureNamespacedContainerName) or, worse, coincidentally match
	// and rewrite something this issue does not own. Only reconcile when
	// serviceName is an actual services.ServiceMap entry.
	if !isEmbeddedService(serviceName) {
		return nil
	}
	existing, err := os.ReadFile(destPath)
	if err != nil {
		return fmt.Errorf("read materialized compose file for %q: %w", serviceName, err)
	}
	rewritten, changed, err := compose.EnsureNamespacedContainerName(string(existing), serviceName, override)
	if err != nil {
		return fmt.Errorf("namespace container_name for %q under --node-dir override: %w", serviceName, err)
	}
	if !changed {
		return nil
	}
	return os.WriteFile(destPath, []byte(rewritten), 0600)
}

// healStaleGPUReservationOnDisk re-materializes an already-materialized embedded
// engine compose that still carries the pre-#1064 nvidia GPU reservation the
// current (darwin) template dropped (citadel-cli#1069). It is the start-path
// complement to composerefresh.Sweep (which only heals at a version-changed
// `citadel work` boot): `citadel run <service>` and the control-center start
// path materialize through ensureComposeFile's create-once fast path, which
// otherwise leaves the stale file untouched forever, so `docker compose up`
// keeps failing with `could not select device driver "nvidia"`.
//
// Guarded darwin-only (the stated "linux/windows byte-identical" requirement)
// and to services.ServiceMap engines only. The actual decision — and the
// hand-edit-preserving hash guard — lives in services.HealStaleGPUReservationOnDisk;
// this wrapper only supplies the current template and known-hash set for the
// service and is a no-op for anything else.
func healStaleGPUReservationOnDisk(destPath, serviceName string) error {
	if !platform.IsDarwin() || !isEmbeddedService(serviceName) {
		return nil
	}
	current, ok := services.ServiceMap[serviceName]
	if !ok {
		return nil
	}
	if _, err := services.HealStaleGPUReservationOnDisk(destPath, current, services.KnownComposeHashes[serviceName]); err != nil {
		return fmt.Errorf("heal stale GPU reservation for %q: %w", serviceName, err)
	}
	return nil
}

// reconcileHostComposeForStart covers canonical manifest/module start paths.
// Missing files get the initial template even when GPU evidence is unknown;
// existing flavors retain the same preservation policy as explicit starts.
// Custom compose paths never acquire embedded-file ownership.
func reconcileHostComposeForStart(name, path string, gpuCount func() int) error {
	if runtime.GOOS != "linux" || !services.HasCPUComposeVariant(name) ||
		filepath.Base(path) != name+".yml" || filepath.Base(filepath.Dir(path)) != "services" {
		return nil
	}
	return ensureComposeFileForHost(filepath.Dir(filepath.Dir(path)), name, runtime.GOOS, gpuCount)
}

// ensureAuxFilesForStart materializes the build-context files (for example a
// Dockerfile) of an embedded service whose canonical compose file is already
// on disk. Boot, module and manifest-wide starts bypass ensureComposeFile, and
// the version-change refresh can rewrite a citadel-owned compose file from a
// pulled image to a build-based template, so without this an upgraded node
// would run `compose up` against a build context that does not exist.
// Idempotent; a no-op for services without aux files, for custom compose
// paths and when the compose file itself is absent.
func ensureAuxFilesForStart(name, path string) error {
	if !isEmbeddedService(name) || filepath.Base(path) != name+".yml" || filepath.Base(filepath.Dir(path)) != "services" {
		return nil
	}
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	if err := services.WriteAuxFiles(filepath.Dir(path), name); err != nil {
		return fmt.Errorf("materialize build context for %q: %w", name, err)
	}
	return nil
}
