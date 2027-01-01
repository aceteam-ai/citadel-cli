// internal/status/swap_preflight.go
//
// Honest warm-on-demand preflight for collectInstalledEngines (citadel-cli#683).
//
// Before this file, an engine was advertised as an installed/swappable model
// purely because its compose YAML existed on disk (engineComposeMaterialized,
// an os.Stat) and a model id resolved. That is a claim about a file, not about
// serveability: it survives exactly the event that makes it false. On a
// disk-pressured node (the normal condition for the RTX-3090-class hardware
// citadel targets, not a fault state) Docker can GC an engine's image while
// the compose YAML and citadel.yaml entry remain untouched, or an operator's
// HF cache directory can be swept, leaving the node advertising a model it
// can no longer load without a multi-GB pull that may exceed the swap budget
// (swapBackgroundMaxDur, swap.go) or die on "no space left on device".
//
// Additional preflight checks close that gap: image present, weights present,
// disk headroom, and Bonsai GPU compatibility. Each is independently
// injectable (package vars, mirroring runningContainerNames in
// running_services.go) so tests
// never need a real docker daemon or a real ~/citadel-cache.
//
// Deliberately NOT duplicated here: auto-start-declared and model-id-resolves
// (the latter already gates collectInstalledEngines via resolveInstalledModel
// returning "") and VRAM-fits-after-eviction (internal/status/preempt.go's
// PlanPreemption, used at deploy time -- wiring it into the heartbeat
// advertisement itself is a larger, separate change, not part of this fix).
package status

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	internalservices "github.com/aceteam-ai/citadel-cli/internal/services"
	"github.com/aceteam-ai/citadel-cli/services"
	"github.com/shirou/gopsutil/v3/disk"
	"gopkg.in/yaml.v3"
)

// diskPressureMinFreeGB is the free-space floor below which the node refuses
// to advertise an installed-but-stopped engine as a fast warm-on-demand
// candidate, even when its image and weights are already present: a start can
// still need to write (a floating `:latest` tag re-pull, a partial/resumed
// weights directory), and the smallest embedded engine's weights alone
// (bonsai's ~3.8GB GGUF) already exceed a token margin. There is no specific
// pull-size estimate available here (unlike a real MODEL_CACHE_PULL, which
// knows the exact repo/file it is about to fetch), so this is a generous,
// engine-agnostic floor rather than internal/jobs/disk_space.go's #828
// required-size-plus-margin arithmetic.
const diskPressureMinFreeGB = 5.0

// diskPressurePercentThreshold: disk usage at/above this percent is "nearly
// full" and refuses the honest advertisement outright even when
// DiskAvailableGB alone looks adequate -- a percent-based signal catches a
// filesystem in a bad state a raw free-byte count can miss, and matches the
// disk_percent gate the citadel-cli#683 issue calls for explicitly.
const diskPressurePercentThreshold = 90.0

// engineGPUComputeCapsFn is injected by tests. basalt and llamampere are
// held to services.ComputeCapFitFor, the rule their advertisement and start use. Bonsai's embedded image is built
// for CUDA architecture 86, so its default GPU selection must not advertise a
// swap candidate until every reported device is known to support at least 8.6.
var engineGPUComputeCapsFn = platform.GPUComputeCapsCached

func engineGPUBlockReason(name string) string {
	switch services.ComputeCapFitFor(name, engineGPUComputeCapsFn) {
	case services.ComputeCapUnknown:
		return "gpu_capability_unknown"
	case services.ComputeCapUnsupported:
		return "gpu_unsupported"
	}
	if name != "bonsai" {
		return ""
	}
	caps := engineGPUComputeCapsFn()
	if len(caps) == 0 {
		return "gpu_capability_unknown"
	}
	// A device known to be too old outweighs one that could not be read, the
	// precedence services.ComputeCapFitFor applies, so the reason does not
	// depend on the order nvidia-smi lists the devices in.
	reason := ""
	for _, cap := range caps {
		parts := strings.Split(cap, ".")
		if len(parts) != 2 {
			reason = "gpu_capability_unknown"
			continue
		}
		major, majorErr := strconv.Atoi(parts[0])
		minor, minorErr := strconv.Atoi(parts[1])
		if majorErr != nil || minorErr != nil || major < 0 || minor < 0 {
			reason = "gpu_capability_unknown"
			continue
		}
		if major < 8 || major == 8 && minor < 6 {
			return "gpu_unsupported"
		}
	}
	return reason
}

// diskHeadroomBlocked reports whether the node's disk state should block
// honest warm-on-demand advertisement. sys.DiskTotalGB<=0 means the collector
// could not read disk metrics at all (no GPU/disk probe, or a probe failure)
// -- that is an ABSENT signal, not a confirmed shortfall, so it never blocks
// (the same fail-open convention status.PlanRAMPreflight and
// internal/jobs.planDiskPreflight already use for an absent requirement).
func diskHeadroomBlocked(sys SystemMetrics) bool {
	if sys.DiskTotalGB <= 0 {
		return false
	}
	if sys.DiskAvailableGB < diskPressureMinFreeGB {
		return true
	}
	if sys.DiskPercent >= diskPressurePercentThreshold {
		return true
	}
	return false
}

// EngineServeablePreflight is the exported entry point citadel-cli#956 adds so
// the node's OWN on-demand swap path (internal/worker/swap.go's
// SwapManager.EnsureResident) can fail fast on a genuinely unserveable engine
// before attempting a doomed multi-GB pull -- defense-in-depth alongside the
// heartbeat honesty check above (collectInstalledEngines), since the image can
// be GC'd in the race between a heartbeat and a dispatch. It is a thin
// composition of the SAME three checks collectInstalledEngines already uses;
// it does not reimplement or weaken any of their fail-open behavior.
//
// Ordering is cheap-first: engineWeightsPresentFn and diskHeadroomBlocked are
// pure local reads (a directory walk, a pre-collected SystemMetrics field),
// while engineImagePresentFn shells out to `docker image inspect` (bounded by
// imageInspectTimeout, but still the only check that can be slow) -- so a
// swap that would fail on weights or disk never pays that cost.
//
// Returns blocked=true with a machine-readable reason
// ("weights_missing" | "disk_pressure" | "image_missing" |
// "gpu_unsupported" | "gpu_capability_unknown") ONLY on a
// confirmed absence or Bonsai GPU incompatibility. Bonsai also blocks when
// its GPU capability cannot be read, because its fixed CUDA build cannot be
// shown to run on that device. Image and disk probes retain their existing
// fail-open behavior when their result is unknown.
func EngineServeablePreflight(configDir, name string, sys SystemMetrics) (blocked bool, reason string) {
	if !engineWeightsPresentFn(name) {
		return true, "weights_missing"
	}
	if diskHeadroomBlocked(sys) {
		return true, "disk_pressure"
	}
	if !engineImagePresentFn(configDir, name) {
		return true, "image_missing"
	}
	if reason := engineGPUBlockReason(name); reason != "" {
		return true, reason
	}
	return false, ""
}

// DiskMetricsOnly reads just the root filesystem's disk usage into a
// SystemMetrics, leaving every other field zero. It is the lightweight
// counterpart to Collector.collectSystemMetrics (memory + a 100ms CPU sample +
// disk) for a caller that only needs diskHeadroomBlocked's inputs and cannot
// afford a full heartbeat-shaped collection on every call --
// SwapManager.EnsureResident (internal/worker/swap.go) runs
// EngineServeablePreflight on every on-demand swap decision, not once per
// ~30s heartbeat tick like collectInstalledEngines above.
//
// Reads the same "/" mount via the same gopsutil call collectSystemMetrics
// uses, so the two never disagree about which filesystem is being measured.
// Returns a zero SystemMetrics (DiskTotalGB<=0) on a read failure --
// diskHeadroomBlocked's own fail-open contract for an absent signal takes it
// from there; this function does not need its own fallback logic.
//
// A plain function, not a package var: unlike engineImagePresentFn/
// engineWeightsPresentFn above, nothing in THIS package calls it internally
// (EngineServeablePreflight takes sys as a parameter), so there is no
// in-package seam that needs stubbing. Callers that need to stub it (the
// SwapManager wiring in internal/worker) inject it through their OWN
// package-private field instead.
func DiskMetricsOnly() SystemMetrics {
	var metrics SystemMetrics
	if d, err := disk.Usage("/"); err == nil {
		metrics.DiskUsedGB = float64(d.Used) / (1024 * 1024 * 1024)
		metrics.DiskTotalGB = float64(d.Total) / (1024 * 1024 * 1024)
		metrics.DiskPercent = d.UsedPercent
		metrics.DiskAvailableGB = float64(d.Free) / (1024 * 1024 * 1024)
	}
	return metrics
}

// engineImageStateFn classifies an engine's compose-declared image. A package
// var (like engineImagePresentFn below) so tests fake it directly rather than
// requiring a real docker/podman daemon. Overridden in tests via
// t.Cleanup-guarded reassignment.
var engineImageStateFn = engineImageStateFor

// engineImagePresentFn checks whether an engine's compose-declared image
// exists in the local container image store. Kept as a separate bool seam for
// the serveability preflight; its production wiring still goes through
// engineImageStateFn so the preflight and the heartbeat's image_pull_required
// marker can never disagree about a ref.
var engineImagePresentFn = defaultEngineImagePresent

// defaultEngineImagePresent is engineImagePresentFn's production wiring: a
// real `<engine> image inspect <ref>`, NOT os.Stat on the compose YAML. This
// is what actually distinguishes "docker GC'd the image, YAML survived" from
// "genuinely never pulled" -- the citadel-cli#683 incident. Works uniformly
// for a build-based engine (bonsai) too: its compose declares BOTH `build:`
// and a fixed `image: localhost/citadel-bonsai:local` (the tag compose assigns to the
// built image), so the same inspect call answers "was it ever built" exactly
// as it answers "was it ever pulled" for a prebuilt-image engine.
func defaultEngineImagePresent(configDir, name string) bool {
	return engineImageStateFn(configDir, name) != imageMissing
}

// engineImageState classifies an engine's compose-declared image for the swap
// preflight (citadel-cli#2233).
type engineImageState int

const (
	// imagePresent: the exact declared ref is in the local store, or the
	// check could not determine otherwise (fail open, see runImageInspect).
	imagePresent engineImageState = iota
	// imagePullable: the exact declared ref is absent locally but it is pinned
	// by digest, so the start's compose up (or EnsureEngineImagePulled) fetches
	// precisely that content. An upgraded node always passes through this
	// state once: it still holds the previous floating-tag image, which never
	// satisfies a digest pin (the inspect is by the full tag@digest ref, and
	// both Docker and Podman resolve that by digest).
	imagePullable
	// imageMissing: absent and not something a start can fetch (a locally
	// built image, a floating tag that was garbage collected, ...), the
	// citadel-cli#683 case.
	imageMissing
)

// engineImageStateFor is the single decision behind defaultEngineImagePresent
// and EnsureEngineImagePulled. An engine with no resolvable image ref carries
// no signal and is imagePresent.
func engineImageStateFor(configDir, name string) engineImageState {
	state, _ := engineImageStateAndRef(configDir, name)
	return state
}

// engineImageStateAndRef is engineImageStateFor plus the one ref it judged,
// so a caller that pulls pulls exactly that ref.
func engineImageStateAndRef(configDir, name string) (engineImageState, string) {
	ref := effectiveEngineImageRef(configDir, name)
	if ref == "" {
		// No fixed image ref to check against -- an engine not in ServiceMap,
		// or a compose file with no `image:` line at all. No signal, so this
		// clause never blocks on its own (fail open, matching the disk clause).
		return imagePresent, ""
	}
	if runImageInspect(engineBinary(), ref) {
		return imagePresent, ref
	}
	if imagePinnedByDigest(ref) {
		return imagePullable, ref
	}
	return imageMissing, ref
}

// engineBinary is the container engine executable the node uses (docker or
// podman).
func engineBinary() string {
	if bin := catalog.SelectContainerRuntime().EngineBin; bin != "" {
		return bin
	}
	return "docker"
}

// imagePinnedByDigest reports whether ref names a remote image by digest
// (`repo:tag@sha256:...`). A localhost/ ref is a compose-built local image and
// is never fetchable, whatever its shape, and neither is a ref that
// interpolates a variable.
func imagePinnedByDigest(ref string) bool {
	return strings.Contains(ref, "@sha256:") && !strings.HasPrefix(ref, "localhost/") && !strings.Contains(ref, "$")
}

// imagePullTailBytes bounds how much engine output is kept for a pull error,
// both in memory and in the message.
const imagePullTailBytes = 2048

// imagePullWaitDelay bounds how long a pull waits for its output pipes after
// the context kills it, so a helper process holding a pipe cannot outlive the
// swap's own ceiling.
const imagePullWaitDelay = 5 * time.Second

// imagePullCooldown is how long a failed pull of one ref is remembered, so a
// registry that is down or refusing is not retried by every routed request.
var imagePullCooldown = 5 * time.Minute

// tailBuffer keeps only the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return n, nil
	}
	if over := len(t.buf) + len(p) - t.max; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// runImagePull runs `<engineBin> pull <ref>`. A package var so tests fake the
// engine without a daemon or registry.
var runImagePull = defaultRunImagePull

func defaultRunImagePull(ctx context.Context, engineBin, ref string) error {
	cmd := exec.CommandContext(ctx, engineBin, "pull", ref)
	out := &tailBuffer{max: imagePullTailBytes}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = imagePullWaitDelay
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return fmt.Errorf("pulling %s: %w", ref, ctx.Err())
	}
	return fmt.Errorf("pulling %s: %w: %s", ref, err, strings.TrimSpace(string(out.buf)))
}

// pullFailures remembers the last failed pull per ref.
var pullFailures = struct {
	sync.Mutex
	m map[string]pullFailure
}{m: map[string]pullFailure{}}

type pullFailure struct {
	err   error
	until time.Time
}

// pullNow is a seam so tests move the clock.
var pullNow = time.Now

// EnsureEngineImagePulled fetches an engine's digest-pinned image when the
// exact pinned ref is not in the local store, so a swap can fail on an
// unavailable image BEFORE it evicts a resident engine (citadel-cli#2233).
// The ref is the one the swap will start (effectiveEngineImageRef), never the
// built-in template's. It does nothing, and returns nil, when the image is
// present, when the presence check could not determine (fail open), or when
// the ref is not pullable (the preflight owns refusing those). A pull failure
// is returned as an error and remembered for imagePullCooldown: until then the
// same error is returned without another pull. The swap must report it, never
// fall back to another image.
func EnsureEngineImagePulled(ctx context.Context, configDir, name string) error {
	state, ref := engineImageStateAndRef(configDir, name)
	if state != imagePullable {
		return nil
	}
	pullFailures.Lock()
	if f, ok := pullFailures.m[ref]; ok && pullNow().Before(f.until) {
		pullFailures.Unlock()
		return fmt.Errorf("%w (not retried until %s)", f.err, f.until.UTC().Format(time.RFC3339))
	}
	pullFailures.Unlock()

	err := runImagePull(ctx, engineBinary(), ref)

	pullFailures.Lock()
	defer pullFailures.Unlock()
	switch {
	case err == nil:
		delete(pullFailures.m, ref)
	case !errors.Is(err, context.Canceled):
		pullFailures.m[ref] = pullFailure{err: err, until: pullNow().Add(imagePullCooldown)}
	}
	return err
}

// imageInspectTimeout bounds the docker/podman `image inspect` subprocess.
// collectInstalledEngines runs synchronously inside Collect() (the whole
// heartbeat collection), so an unbounded call here would let a
// wedged/unreachable daemon hang the ENTIRE heartbeat, not just this one
// field -- caught in review of citadel-cli#683's first pass. A package var
// (not a const) so a test can shrink it to force the timeout path without an
// actual multi-second sleep. Mirrors the bounded-docker-call pattern already
// used for footprint collection (footprint.go's footprintCollectTimeout).
var imageInspectTimeout = 5 * time.Second

// runImageInspect runs `<engineBin> image inspect <ref>` and classifies the
// result. A package var (like engineImagePresentFn/engineWeightsPresentFn
// above) so tests can point engineBin at a fake command and drive the
// error-handling branches directly, without a real docker/podman daemon.
//
// The classification is the fix for the citadel-cli#683 review finding: a
// naive `err == nil` check treats EVERY failure -- genuine "no such image",
// AND daemon-unreachable/restarting, missing binary, permission-denied, or a
// timeout -- as "image absent". A routine `systemctl restart docker` at
// heartbeat time would then make every installed-but-stopped engine
// node-wide flip to image_missing even though every image is present,
// exactly the "confidently wrong signal" #683 itself warns against, just
// moved from "file exists" to "docker call succeeded". Only a command that
// ran to completion AND whose stderr clearly reports a genuine miss counts as
// absent; everything else fails OPEN (does not block) -- when in doubt, a
// false "swappable" is the pre-existing, already-accepted risk, while a false
// "blocked" is a NEW regression this check must not introduce.
var runImageInspect = defaultRunImageInspect

func defaultRunImageInspect(engineBin, ref string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), imageInspectTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, engineBin, "image", "inspect", ref)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true // present
	}
	if ctx.Err() == context.DeadlineExceeded {
		return true // couldn't determine in time -- fail open, not blocked
	}
	if imageGenuinelyMissing(stderr.String()) {
		return false // confirmed absent
	}
	// *exec.Error (binary not found), a daemon-connection error, permission
	// denied, or any output we can't positively classify as a genuine miss --
	// couldn't determine, so fail open.
	return true
}

// imageGenuinelyMissing reports whether stderr output from `image inspect`
// clearly indicates the image is confirmed absent, as opposed to some other
// failure (daemon unreachable, permission denied, ...). docker emits
// "No such image", podman emits "no such image" / "image not known".
// Deliberately conservative: an unrecognized message is NOT treated as a
// genuine miss (see runImageInspect's doc comment for why that direction is
// load-bearing).
func imageGenuinelyMissing(stderrOutput string) bool {
	s := strings.ToLower(stderrOutput)
	return strings.Contains(s, "no such image") || strings.Contains(s, "image not known")
}

// engineImageRef returns the `image:` value declared in an engine's built-in
// template (services.ServiceMap[name]), or "" if the engine or the field is
// absent. The ref a swap actually starts comes from effectiveEngineImageRef.
func engineImageRef(name string) string {
	compose, ok := services.ServiceMap[name]
	if !ok {
		return ""
	}
	return composeImageRef(compose, name)
}

// composeImageRef returns the `image:` value for service `service` in compose
// content. A hand-edited file can declare several services, and Go's map
// iteration order would otherwise make the answer nondeterministic; the caller
// that knows the engine passes its name. With no name it falls back to the
// lexicographically first service declaring an image, which is at least stable.
func composeImageRef(content string, service ...string) string {
	var doc struct {
		Services map[string]struct {
			Image string `yaml:"image"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		return ""
	}
	if len(service) > 0 && service[0] != "" {
		return doc.Services[service[0]].Image
	}
	names := make([]string, 0, len(doc.Services))
	for name := range doc.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if svc := doc.Services[name]; svc.Image != "" {
			return svc.Image
		}
	}
	return ""
}

// maxComposeFileBytes bounds the materialized compose file this reads.
const maxComposeFileBytes = 1 << 20

// hostGPUCountFn is the host's NVIDIA GPU evidence (negative: unknown). A
// package var so tests pick the host.
var hostGPUCountFn = platform.NvidiaGPUCountForCompose

// hostGOOS is a seam for the same reason.
var hostGOOS = runtime.GOOS

// nativeEngineAvailableFn reports whether an engine's native binary is on PATH.
// A package var so tests pick the host (mirrors hostGPUCountFn/hostGOOS).
var nativeEngineAvailableFn = internalservices.IsNativeAvailable

// swapManifestService is the subset of a citadel.yaml service entry the image
// check needs. The manifest, not just the canonical services/<name>.yml, is
// what the start actually runs: a service may pin a compose_file elsewhere.
type swapManifestService struct {
	Name        string `yaml:"name"`
	Type        string `yaml:"type"`
	ComposeFile string `yaml:"compose_file"`
}

// manifestServiceForSwap returns name's entry from <configDir>/citadel.yaml. A
// missing or unparseable manifest, or an absent service, is (zero,false): the
// caller then falls back to the canonical embedded path exactly as before.
func manifestServiceForSwap(configDir, name string) (swapManifestService, bool) {
	if configDir == "" {
		return swapManifestService{}, false
	}
	data, err := os.ReadFile(filepath.Join(configDir, "citadel.yaml"))
	if err != nil {
		return swapManifestService{}, false
	}
	var doc struct {
		Services []swapManifestService `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return swapManifestService{}, false
	}
	for _, svc := range doc.Services {
		if svc.Name == name {
			return svc, true
		}
	}
	return swapManifestService{}, false
}

// canonicalComposePath is the embedded path a service is materialized to.
func canonicalComposePath(configDir, name string) string {
	return filepath.Join(configDir, "services", name+".yml")
}

// composeFileFor resolves the compose file the start will run: the manifest's
// compose_file when it names one, else the canonical path. custom reports that
// the file is not the canonical services/<name>.yml, so the start leaves it
// untouched (no host-flavor rewrite) and its declared image is authoritative.
// A rejected (escaping) compose_file is ("", true): the caller must not fall
// back to the canonical file, because the start would not run it either.
func composeFileFor(configDir, name string, spec swapManifestService, found bool) (path string, custom bool) {
	canonical := canonicalComposePath(configDir, name)
	if found {
		composeFile := strings.TrimSpace(spec.ComposeFile)
		if composeFile != "" {
			if configDir == "" {
				return "", true
			}
			if p, err := platform.ValidatePathWithinDir(configDir, composeFile); err == nil {
				return p, !sameComposePath(p, canonical)
			}
			return "", true
		}
	}
	if configDir == "" {
		return "", false
	}
	return canonical, false
}

// sameComposePath compares two compose paths the way ValidatePathWithinDir
// normalizes them (filepath.Abs, NOT EvalSymlinks), so a manifest compose_file
// that names the canonical file is not mistaken for a custom one. Resolution of
// symlinks is deliberately left to readComposeFileForImage's Lstat: a symlinked
// canonical file must still read as unusable, not as its target.
func sameComposePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return absA == absB
}

// readComposeFileForImage reads the compose file at path and reports whether
// the path exists. present=true with content=="" means it exists but cannot be
// trusted (a symlink, non-regular file, oversized, or unreadable): the caller
// must fail open to "no pull signal" rather than fall back to the host template,
// because the start will use THIS file, not the template.
func readComposeFileForImage(path string) (content string, present bool) {
	if path == "" {
		return "", false
	}
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		return "", true
	}
	if !info.Mode().IsRegular() || info.Size() > maxComposeFileBytes {
		return "", true
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", true
	}
	return string(data), true
}

// engineStartsNatively reports whether the start for name will run a native
// binary instead of a compose container: type: native always does, type: docker
// never does, and an unpinned type follows ServiceHandler's own resolveKind rule
// (the engine's native binary is on PATH). A native engine must not pull a
// container image.
func engineStartsNatively(name string, spec swapManifestService) bool {
	switch spec.Type {
	case "native":
		return true
	case "docker":
		return false
	}
	return nativeEngineAvailableFn(name)
}

// effectiveEngineImageRef returns the image ref the compose file a swap will
// START declares (citadel-cli#2233), which is not always the built-in
// template: ServiceHandler.ensureEmbeddedComposeFile materializes the host's
// CPU or GPU flavor (services.SelectComposeForHost) and leaves an existing
// file alone. So: the manifest's compose_file (or the canonical
// <configDir>/services/<name>.yml) wins, whatever it names (a hand-edited or
// preserved file included), except that a canonical file identical to a known
// template of the other GPU flavor is read as the host selection, because the
// start rewrites it to that (the same rule as
// compose.ReconcileCPUComposeOnDisk). With no materialized file the host
// selection is used, unless the engine starts natively (no image at all). The
// preflight, the heartbeat and the pull all use this one ref, so the image
// pulled is the image started.
func effectiveEngineImageRef(configDir, name string) string {
	spec, found := manifestServiceForSwap(configDir, name)
	if engineStartsNatively(name, spec) {
		return ""
	}
	path, custom := composeFileFor(configDir, name, spec, found)
	onDisk, present := readComposeFileForImage(path)
	if present && onDisk == "" {
		return "" // unusable file: fail open to no pull signal
	}
	if !present && custom {
		return "" // manifest points at a missing (or rejected) custom compose file
	}
	if present && custom {
		return composeImageRef(onDisk, name) // operator-owned file, used verbatim
	}
	selection := services.SelectComposeForHost(name, hostGOOS, hostGPUCountFn)
	if present {
		known := services.KnownComposeHashes[name][fmt.Sprintf("%x", sha256.Sum256([]byte(onDisk)))]
		if known && selection.Embedded && !selection.PreserveExisting && hostGOOS == "linux" &&
			services.ComposeDeclaresNvidiaReservation(onDisk) != services.ComposeDeclaresNvidiaReservation(selection.Content) {
			return composeImageRef(selection.Content, name)
		}
		return composeImageRef(onDisk, name)
	}
	if !selection.Embedded {
		return ""
	}
	return composeImageRef(selection.Content, name)
}

// engineWeightsPresentFn checks whether an engine's canonical cache directory
// (services.EngineCacheDirs, citadel-cli#682/#906) actually holds weights on
// disk. A package var for the same testability reason as
// engineImagePresentFn above.
var engineWeightsPresentFn = defaultEngineWeightsPresent

// defaultEngineWeightsPresent is engineWeightsPresentFn's production wiring.
// "Holds them" is deliberately coarse for v1 (dir exists and is non-empty),
// per citadel-cli#683: over-engineering a per-file manifest check here is out
// of scope, and for engines sharing the HF-hub cache directory (vllm, sglang,
// diffusers, ...) this can under-detect a missing model for one specific
// engine when ANOTHER hf-hub engine's weights are present in the same shared
// directory -- a known, accepted v1 approximation, not a correctness bug this
// change claims to close.
func defaultEngineWeightsPresent(name string) bool {
	cache, ok := services.EngineCacheDirs[name]
	if !ok {
		// No cache-dir mapping for this engine (e.g. a future ServiceMap entry
		// not yet added to EngineCacheDirs) -- no signal, fail open.
		return true
	}
	dir := filepath.Join(citadelCacheBaseDirFn(), cache.Dir)
	return cacheDirTotalSize(dir) > 0
}

// citadelCacheBaseDirFn resolves ~/citadel-cache, the fixed host path every
// embedded compose file's cache volume mount is rooted at
// (services.EngineCacheDirs, TestEngineCacheDirsMatchComposeMounts). A
// package var so tests point it at a temp directory instead of this
// machine's real home directory.
//
// Deliberately NOT internal/jobs.hfCacheBaseDir's env-override-aware
// resolution (HF_HUB_CACHE/HUGGINGFACE_HUB_CACHE/HF_HOME/XDG_CACHE_HOME):
// those affect where a HOST-SIDE `hf download` subprocess writes, but the
// compose bind-mount source the ENGINE CONTAINER actually reads from is this
// fixed path regardless of that subprocess's env -- and "does the container
// have weights to load" is exactly what this check answers. internal/status
// cannot import internal/jobs (jobs already imports status -- an import
// cycle), so this is a second, narrower resolver rather than a shared one.
var citadelCacheBaseDirFn = defaultCitadelCacheBaseDir

func defaultCitadelCacheBaseDir() string {
	home, err := platform.UserHomeDir()
	if err != nil {
		return "citadel-cache"
	}
	return filepath.Join(home, "citadel-cache")
}

// EngineCacheDirSize reports the total size in bytes of engine `name`'s
// canonical cache directory (services.EngineCacheDirs), and whether the
// engine has a cache-dir mapping at all. mapped=false means "no mapping" --
// citadel-cli#835's before/after weights-pull sampling
// (internal/worker/swap.go) must treat that as UNKNOWN, never as a measured
// zero: an unmapped engine (a future ServiceMap entry not yet added to this
// table) could still have pulled real weights through a path this function
// cannot see, and resolving that to "no pull happened" would be exactly the
// guessed-false #717 already ruled out for this field. Reuses the same
// citadelCacheBaseDirFn/cacheDirTotalSize seams defaultEngineWeightsPresent
// does, so a test that stubs those for THIS package's own tests gets
// identical behavior here with no separate wiring.
func EngineCacheDirSize(name string) (bytes int64, mapped bool) {
	cache, ok := services.EngineCacheDirs[name]
	if !ok {
		return 0, false
	}
	dir := filepath.Join(citadelCacheBaseDirFn(), cache.Dir)
	return cacheDirTotalSize(dir), true
}

// cacheDirTotalSize sums the sizes of every regular file under dir,
// recursively. Returns 0 if dir cannot be walked (in particular, if it does
// not exist -- the normal case for weights never pulled, or a directory
// Docker's own GC left untouched but an operator or disk-pressure GC (#682
// P5) swept). Deliberately re-implemented here rather than imported: the
// existing internal/jobs.dirTotalSize is unexported in a package
// internal/status cannot import (see citadelCacheBaseDirFn's comment).
func cacheDirTotalSize(dir string) int64 {
	var total int64
	filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		total += info.Size()
		return nil
	})
	return total
}
