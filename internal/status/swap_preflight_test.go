// internal/status/swap_preflight_test.go
//
// Unit tests for citadel-cli#683's honest warm-on-demand preflight. None of
// these rely on a real docker/podman daemon or a real ~/citadel-cache: every
// I/O seam (engineImagePresentFn, engineWeightsPresentFn,
// citadelCacheBaseDirFn) is a package var overridden here, mirroring the
// existing runningContainerNames injection pattern.
package status

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/services"
)

// --- diskHeadroomBlocked (pure function) ---------------------------------

func TestDiskHeadroomBlocked_NoSignalNeverBlocks(t *testing.T) {
	// DiskTotalGB<=0 means the collector never read disk metrics at all -- an
	// ABSENT signal, not a confirmed shortfall, so it must never block.
	if diskHeadroomBlocked(SystemMetrics{}) {
		t.Errorf("expected no block on a zero-value (absent) SystemMetrics")
	}
	if diskHeadroomBlocked(SystemMetrics{DiskAvailableGB: 0.001, DiskPercent: 99.9, DiskTotalGB: 0}) {
		t.Errorf("expected no block when DiskTotalGB<=0 even with alarming other fields")
	}
}

func TestDiskHeadroomBlocked_LowFreeBytesBlocks(t *testing.T) {
	sys := SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 2, DiskPercent: 60}
	if !diskHeadroomBlocked(sys) {
		t.Errorf("expected block: free space (%vGB) is below the %vGB floor", sys.DiskAvailableGB, diskPressureMinFreeGB)
	}
}

func TestDiskHeadroomBlocked_HighPercentBlocks(t *testing.T) {
	// Plenty of free bytes in absolute terms, but the percentage signal alone
	// must still block per the issue's explicit "disk_percent below threshold"
	// clause.
	sys := SystemMetrics{DiskTotalGB: 2000, DiskAvailableGB: 40, DiskPercent: 95}
	if !diskHeadroomBlocked(sys) {
		t.Errorf("expected block: disk_percent (%v) is at/above the %v threshold", sys.DiskPercent, diskPressurePercentThreshold)
	}
}

func TestDiskHeadroomBlocked_HealthyDiskDoesNotBlock(t *testing.T) {
	sys := SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 100, DiskPercent: 50}
	if diskHeadroomBlocked(sys) {
		t.Errorf("expected no block on a healthy disk")
	}
}

// --- engineImageRef / defaultEngineImagePresent ---------------------------

// Every current services.ServiceMap entry (including build-based bonsai)
// declares a fixed `image:` tag with no env-var interpolation -- the
// property defaultEngineImagePresent's doc comment relies on. If a future
// engine's compose drops this, this test catches it (and that engine would
// silently fail open on the image-present check, per engineImageRef's
// documented behavior).
func TestEngineImageRefResolvesForEveryServiceMapEntry(t *testing.T) {
	for name := range services.ServiceMap {
		if ref := engineImageRef(name); ref == "" {
			t.Errorf("engineImageRef(%q) = \"\", want a non-empty image tag", name)
		}
	}
}

func TestEngineImageRef_UnknownEngineReturnsEmpty(t *testing.T) {
	if ref := engineImageRef("no-such-engine"); ref != "" {
		t.Errorf("engineImageRef(unknown) = %q, want empty", ref)
	}
}

func TestDefaultEngineImagePresent_NoRefFailsOpen(t *testing.T) {
	// An engine with no resolvable image ref carries no signal -- the check
	// must never manufacture a block from nothing.
	if !defaultEngineImagePresent("", "no-such-engine") {
		t.Errorf("expected fail-open (true) for an engine with no image ref")
	}
}

// --- runImageInspect / defaultRunImageInspect error-handling ---------------
//
// These drive the REAL error-handling branch (not the stubbed-bool
// engineImagePresentFn), per citadel-cli#683's review finding: a naive
// `err == nil` check collapsed "genuine no-such-image" and "couldn't
// determine" (daemon down, binary missing, permission denied, timeout) into
// the same "absent" result. Each test injects a raw exec failure via a fake
// script/binary and asserts the classification.

// writeFakeCommand writes an executable shell script at dir/name that prints
// output to stderr and exits with the given code. Returns the script's path,
// suitable to pass as engineBin to runImageInspect.
func writeFakeCommand(t *testing.T, dir, name, stderrOutput string, exitCode int) string {
	t.Helper()
	path := filepath.Join(dir, name)
	script := "#!/bin/sh\n"
	if stderrOutput != "" {
		script += "echo '" + stderrOutput + "' 1>&2\n"
	}
	script += "exit " + strconv.Itoa(exitCode) + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunImageInspect_GenuineMissReturnsFalse(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeCommand(t, dir, "fake-docker", "Error: No such image: myref", 1)
	if runImageInspect(bin, "myref") {
		t.Errorf("expected false (blocked) for a genuine 'No such image' report")
	}
}

func TestRunImageInspect_PodmanGenuineMissReturnsFalse(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeCommand(t, dir, "fake-podman", "Error: myref: image not known", 1)
	if runImageInspect(bin, "myref") {
		t.Errorf("expected false (blocked) for podman's 'image not known' report")
	}
}

func TestRunImageInspect_DaemonUnreachableFailsOpen(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeCommand(t, dir, "fake-docker",
		"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?", 1)
	if !runImageInspect(bin, "myref") {
		t.Errorf("expected true (fail open) when the daemon is unreachable -- this is the exact citadel-cli#683 review regression (a restarting daemon must not flip every engine to image_missing)")
	}
}

func TestRunImageInspect_PermissionDeniedFailsOpen(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeCommand(t, dir, "fake-docker",
		"Got permission denied while trying to connect to the Docker daemon socket", 1)
	if !runImageInspect(bin, "myref") {
		t.Errorf("expected true (fail open) on a permission-denied failure")
	}
}

func TestRunImageInspect_UnrecognizedOutputFailsOpen(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeCommand(t, dir, "fake-docker", "", 1) // exits 1, no stderr at all
	if !runImageInspect(bin, "myref") {
		t.Errorf("expected true (fail open) when the failure can't be positively classified as a genuine miss")
	}
}

func TestRunImageInspect_BinaryNotFoundFailsOpen(t *testing.T) {
	// exec.Command returns *exec.Error (not a process exit) when the binary
	// itself doesn't exist -- must still fail open, not block.
	if !runImageInspect("/no/such/binary-xyz-citadel-683", "myref") {
		t.Errorf("expected true (fail open) when the engine binary is not found")
	}
}

func TestRunImageInspect_SuccessReturnsTrue(t *testing.T) {
	dir := t.TempDir()
	bin := writeFakeCommand(t, dir, "fake-docker", "", 0)
	if !runImageInspect(bin, "myref") {
		t.Errorf("expected true when the command exits 0")
	}
}

func TestRunImageInspect_TimeoutFailsOpen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-docker-slow")
	// `exec sleep` replaces the shell process image rather than forking a
	// child, so exec.CommandContext's SIGKILL-on-deadline actually terminates
	// the sleeping process immediately instead of leaving a grandchild
	// holding the captured-stderr pipe open until it finishes on its own.
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 0.3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	origTimeout := imageInspectTimeout
	imageInspectTimeout = 20 * time.Millisecond
	t.Cleanup(func() { imageInspectTimeout = origTimeout })

	if !runImageInspect(path, "myref") {
		t.Errorf("expected true (fail open) on a context-deadline timeout, not a block")
	}
}

func TestImageGenuinelyMissing_CaseInsensitive(t *testing.T) {
	if !imageGenuinelyMissing("ERROR: No Such Image: foo") {
		t.Errorf("expected case-insensitive match for docker's message")
	}
	if !imageGenuinelyMissing("bar: Image Not Known") {
		t.Errorf("expected case-insensitive match for podman's message")
	}
	if imageGenuinelyMissing("connection refused") {
		t.Errorf("expected no match for an unrelated failure message")
	}
}

// --- defaultEngineWeightsPresent / citadelCacheBaseDirFn ------------------

func TestDefaultEngineWeightsPresent_EmptyDirIsAbsent(t *testing.T) {
	dir := t.TempDir()
	origBase := citadelCacheBaseDirFn
	citadelCacheBaseDirFn = func() string { return dir }
	t.Cleanup(func() { citadelCacheBaseDirFn = origBase })

	// bonsai's cache dir under the temp base exists but is empty.
	cache := services.EngineCacheDirs["bonsai"]
	if err := os.MkdirAll(filepath.Join(dir, cache.Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if defaultEngineWeightsPresent("bonsai") {
		t.Errorf("expected weights NOT present in an empty cache directory")
	}
}

func TestDefaultEngineWeightsPresent_NonEmptyDirIsPresent(t *testing.T) {
	dir := t.TempDir()
	origBase := citadelCacheBaseDirFn
	citadelCacheBaseDirFn = func() string { return dir }
	t.Cleanup(func() { citadelCacheBaseDirFn = origBase })

	cache := services.EngineCacheDirs["bonsai"]
	weightsDir := filepath.Join(dir, cache.Dir)
	if err := os.MkdirAll(weightsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(weightsDir, "Bonsai-27B-Q1_0.gguf"), []byte("fake-weights"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !defaultEngineWeightsPresent("bonsai") {
		t.Errorf("expected weights present when the cache dir has a non-empty file")
	}
}

func TestDefaultEngineWeightsPresent_MissingDirIsAbsent(t *testing.T) {
	dir := t.TempDir() // exists, but no engine subdirectory ever created
	origBase := citadelCacheBaseDirFn
	citadelCacheBaseDirFn = func() string { return dir }
	t.Cleanup(func() { citadelCacheBaseDirFn = origBase })

	if defaultEngineWeightsPresent("bonsai") {
		t.Errorf("expected weights NOT present when the cache dir was never created")
	}
}

func TestDefaultEngineWeightsPresent_UnknownEngineFailsOpen(t *testing.T) {
	if !defaultEngineWeightsPresent("no-such-engine") {
		t.Errorf("expected fail-open (true) for an engine with no EngineCacheDirs entry")
	}
}

// --- collectInstalledEngines integration: the three new clauses -----------

// TestCollectInstalledEngines_ImageMissingBlocksSwap pins the exact incident
// citadel-cli#683 describes: the compose YAML survived (writeInstalledEngine
// materializes it) but the image was GC'd. The entry must still be reported
// (so the platform can render why), but must NOT read as a fast warm-on-
// demand candidate -- SwapBlocked=true, reason "image_missing", no VRAM
// estimate attached.
func TestCollectInstalledEngines_ImageMissingBlocksSwap(t *testing.T) {
	dir := t.TempDir()
	writeInstalledEngine(t, dir, "bonsai", "")

	origState, origWeights := engineImageStateFn, engineWeightsPresentFn
	engineImageStateFn = func(string, string) engineImageState { return imageMissing } // "GC'd"
	engineWeightsPresentFn = func(string) bool { return true }
	t.Cleanup(func() {
		engineImageStateFn = origState
		engineWeightsPresentFn = origWeights
	})

	c := NewCollector(CollectorConfig{ConfigDir: dir, ModelHotswap: true})
	got := c.collectInstalledEngines(map[string]struct{}{}, map[string]struct{}{}, SystemMetrics{})

	var bonsai *ServiceInfo
	for i := range got {
		if got[i].Name == "bonsai" {
			bonsai = &got[i]
		}
	}
	if bonsai == nil {
		t.Fatalf("expected bonsai still reported despite the missing image, got %+v", got)
	}
	if !bonsai.SwapBlocked {
		t.Errorf("SwapBlocked = false, want true")
	}
	if bonsai.SwapBlockedReason != "image_missing" {
		t.Errorf("SwapBlockedReason = %q, want %q", bonsai.SwapBlockedReason, "image_missing")
	}
	if bonsai.VRAMEstimateMB != 0 {
		t.Errorf("VRAMEstimateMB = %d, want 0 (no confidently-wrong ETA number for a blocked engine)", bonsai.VRAMEstimateMB)
	}
	// Status/Resident are unaffected -- still an honest "installed, not
	// running" statement, just no longer advertised as swappable.
	if bonsai.Status != ServiceStatusStopped {
		t.Errorf("Status = %q, want stopped", bonsai.Status)
	}
	if bonsai.Resident == nil || *bonsai.Resident {
		t.Errorf("Resident = %v, want non-nil false", bonsai.Resident)
	}
}

func TestCollectInstalledEngines_WeightsMissingBlocksSwap(t *testing.T) {
	dir := t.TempDir()
	writeInstalledEngine(t, dir, "bonsai", "")

	origState, origWeights := engineImageStateFn, engineWeightsPresentFn
	engineImageStateFn = func(string, string) engineImageState { return imagePresent }
	engineWeightsPresentFn = func(string) bool { return false } // cache swept
	t.Cleanup(func() {
		engineImageStateFn = origState
		engineWeightsPresentFn = origWeights
	})

	c := NewCollector(CollectorConfig{ConfigDir: dir, ModelHotswap: true})
	got := c.collectInstalledEngines(map[string]struct{}{}, map[string]struct{}{}, SystemMetrics{})

	var bonsai *ServiceInfo
	for i := range got {
		if got[i].Name == "bonsai" {
			bonsai = &got[i]
		}
	}
	if bonsai == nil {
		t.Fatalf("expected bonsai still reported despite the missing weights, got %+v", got)
	}
	if !bonsai.SwapBlocked {
		t.Errorf("SwapBlocked = false, want true")
	}
	if bonsai.SwapBlockedReason != "weights_missing" {
		t.Errorf("SwapBlockedReason = %q, want %q", bonsai.SwapBlockedReason, "weights_missing")
	}
	if bonsai.VRAMEstimateMB != 0 {
		t.Errorf("VRAMEstimateMB = %d, want 0", bonsai.VRAMEstimateMB)
	}
}

// TestCollectInstalledEngines_DiskPressureBlocksSwap pins the clause the
// issue calls out as the one "a well-resourced box never exercises and a
// consumer box exercises constantly": image and weights are BOTH present,
// but the node is nearly full.
func TestCollectInstalledEngines_DiskPressureBlocksSwap(t *testing.T) {
	dir := t.TempDir()
	writeInstalledEngine(t, dir, "bonsai", "")
	stubHotswapPreflightPass(t) // image/weights both pass; only disk blocks

	c := NewCollector(CollectorConfig{ConfigDir: dir, ModelHotswap: true})
	sys := SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 2, DiskPercent: 99}
	got := c.collectInstalledEngines(map[string]struct{}{}, map[string]struct{}{}, sys)

	var bonsai *ServiceInfo
	for i := range got {
		if got[i].Name == "bonsai" {
			bonsai = &got[i]
		}
	}
	if bonsai == nil {
		t.Fatalf("expected bonsai still reported despite disk pressure, got %+v", got)
	}
	if !bonsai.SwapBlocked {
		t.Errorf("SwapBlocked = false, want true")
	}
	if bonsai.SwapBlockedReason != "disk_pressure" {
		t.Errorf("SwapBlockedReason = %q, want %q", bonsai.SwapBlockedReason, "disk_pressure")
	}
	if bonsai.VRAMEstimateMB != 0 {
		t.Errorf("VRAMEstimateMB = %d, want 0", bonsai.VRAMEstimateMB)
	}
}

// TestCollectInstalledEngines_AllChecksPassAdvertisedAsBefore is the explicit
// happy-path pin the issue's fix demands: when every clause passes, the
// entry is advertised exactly as it was pre-#683 -- crucially, the NEW
// SwapBlocked/SwapBlockedReason fields must be entirely ABSENT from the
// marshaled JSON, not merely false/empty, so a platform that doesn't know
// about them yet sees a byte-identical payload.
func TestCollectInstalledEngines_AllChecksPassAdvertisedAsBefore(t *testing.T) {
	dir := t.TempDir()
	writeInstalledEngine(t, dir, "bonsai", "")
	stubHotswapPreflightPass(t)

	c := NewCollector(CollectorConfig{ConfigDir: dir, ModelHotswap: true})
	sys := SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 100, DiskPercent: 40}
	got := c.collectInstalledEngines(map[string]struct{}{}, map[string]struct{}{}, sys)

	if len(got) != 1 {
		t.Fatalf("expected exactly one advertised engine, got %d: %+v", len(got), got)
	}
	bonsai := got[0]
	if bonsai.SwapBlocked {
		t.Errorf("SwapBlocked = true, want false")
	}
	if bonsai.SwapBlockedReason != "" {
		t.Errorf("SwapBlockedReason = %q, want empty", bonsai.SwapBlockedReason)
	}
	if bonsai.ImagePullRequired {
		t.Errorf("ImagePullRequired = true, want false when the exact image ref is present")
	}
	if want := engineVRAMEstimateMB["bonsai"]; bonsai.VRAMEstimateMB != want {
		t.Errorf("VRAMEstimateMB = %d, want the table estimate %d", bonsai.VRAMEstimateMB, want)
	}

	b, err := json.Marshal(bonsai)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Contains(s, "swap_blocked") {
		t.Errorf("flag-off-equivalent JSON must not contain a swap_blocked key: %s", s)
	}
	if strings.Contains(s, "image_pull_required") {
		t.Errorf("JSON for a present image must not contain image_pull_required: %s", s)
	}
}

// TestCollectInstalledEngines_PinnedImageNotPulledAdvertisedWithMarker is the
// citadel-cli#2240 follow-up to #2236: a digest-pinned image that is absent
// locally is PULLABLE, not missing, so the engine stays a warm-on-demand
// candidate (VRAM estimate attached, no swap_blocked) and carries the
// additive image_pull_required marker for the one-time fetch.
func TestCollectInstalledEngines_PinnedImageNotPulledAdvertisedWithMarker(t *testing.T) {
	dir := t.TempDir()
	writeInstalledEngine(t, dir, "llamacpp", "LLAMACPP_MODEL=my-model.gguf\n")

	origState, origWeights := engineImageStateFn, engineWeightsPresentFn
	engineImageStateFn = func(string, string) engineImageState { return imagePullable }
	engineWeightsPresentFn = func(string) bool { return true }
	t.Cleanup(func() {
		engineImageStateFn = origState
		engineWeightsPresentFn = origWeights
	})

	c := NewCollector(CollectorConfig{ConfigDir: dir, ModelHotswap: true})
	got := c.collectInstalledEngines(map[string]struct{}{}, map[string]struct{}{}, SystemMetrics{})

	var llamacpp *ServiceInfo
	for i := range got {
		if got[i].Name == "llamacpp" {
			llamacpp = &got[i]
		}
	}
	if llamacpp == nil {
		t.Fatalf("expected llamacpp advertised with a pullable image, got %+v", got)
	}
	if llamacpp.SwapBlocked {
		t.Errorf("SwapBlocked = true, want false: a pullable pinned image must not block the swap")
	}
	if llamacpp.SwapBlockedReason != "" {
		t.Errorf("SwapBlockedReason = %q, want empty", llamacpp.SwapBlockedReason)
	}
	if !llamacpp.ImagePullRequired {
		t.Errorf("ImagePullRequired = false, want true for an absent pinned image")
	}
	if want := engineVRAMEstimateMB["llamacpp"]; llamacpp.VRAMEstimateMB != want {
		t.Errorf("VRAMEstimateMB = %d, want the normal estimate %d (still a fast-swap candidate)", llamacpp.VRAMEstimateMB, want)
	}
	if llamacpp.Status != ServiceStatusStopped {
		t.Errorf("Status = %q, want stopped", llamacpp.Status)
	}
	if llamacpp.Resident == nil || *llamacpp.Resident {
		t.Errorf("Resident = %v, want non-nil false", llamacpp.Resident)
	}

	b, err := json.Marshal(llamacpp)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `"image_pull_required":true`) {
		t.Errorf("JSON must carry the additive image_pull_required marker: %s", s)
	}
	if strings.Contains(s, "swap_blocked") {
		t.Errorf("a pullable image must not set swap_blocked: %s", s)
	}
}

// --- EngineServeablePreflight (citadel-cli#956) ----------------------------
//
// The exported entry point internal/worker's SwapManager.EnsureResident calls
// before starting a NEW engine. It is a thin composition of the exact same
// three checks collectInstalledEngines above already exercises, so these
// tests focus on the composition (ordering, which reason wins, the fail-open
// pass-through) rather than re-testing each check's own edge cases.

func TestEngineServeablePreflight_WeightsMissingBlocks(t *testing.T) {
	origImg, origWeights := engineImagePresentFn, engineWeightsPresentFn
	engineImagePresentFn = func(string, string) bool { return true }
	engineWeightsPresentFn = func(string) bool { return false } // cache swept
	t.Cleanup(func() {
		engineImagePresentFn = origImg
		engineWeightsPresentFn = origWeights
	})

	blocked, reason := EngineServeablePreflight("", "bonsai", SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 100, DiskPercent: 40})
	if !blocked {
		t.Fatalf("expected blocked=true")
	}
	if reason != "weights_missing" {
		t.Errorf("reason = %q, want %q", reason, "weights_missing")
	}
}

func TestEngineServeablePreflight_DiskPressureBlocks(t *testing.T) {
	origImg, origWeights := engineImagePresentFn, engineWeightsPresentFn
	engineImagePresentFn = func(string, string) bool { return true }
	engineWeightsPresentFn = func(string) bool { return true }
	t.Cleanup(func() {
		engineImagePresentFn = origImg
		engineWeightsPresentFn = origWeights
	})

	blocked, reason := EngineServeablePreflight("", "bonsai", SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 1, DiskPercent: 95})
	if !blocked {
		t.Fatalf("expected blocked=true")
	}
	if reason != "disk_pressure" {
		t.Errorf("reason = %q, want %q", reason, "disk_pressure")
	}
}

func TestEngineServeablePreflight_ImageMissingBlocks(t *testing.T) {
	origImg, origWeights := engineImagePresentFn, engineWeightsPresentFn
	engineImagePresentFn = func(string, string) bool { return false } // "GC'd"
	engineWeightsPresentFn = func(string) bool { return true }
	t.Cleanup(func() {
		engineImagePresentFn = origImg
		engineWeightsPresentFn = origWeights
	})

	blocked, reason := EngineServeablePreflight("", "bonsai", SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 100, DiskPercent: 40})
	if !blocked {
		t.Fatalf("expected blocked=true")
	}
	if reason != "image_missing" {
		t.Errorf("reason = %q, want %q", reason, "image_missing")
	}
}

func TestEngineServeablePreflight_AllPassNotBlocked(t *testing.T) {
	stubHotswapPreflightPass(t)

	blocked, reason := EngineServeablePreflight("", "bonsai", SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 100, DiskPercent: 40})
	if blocked {
		t.Errorf("expected blocked=false, got reason %q", reason)
	}
	if reason != "" {
		t.Errorf("reason = %q, want empty", reason)
	}
}

// TestEngineServeablePreflight_CouldntDetermineFailsOpen pins the load-bearing
// direction: EngineServeablePreflight must reuse engineImagePresentFn's own
// "couldn't determine" classification unweakened -- a daemon-unreachable/
// timeout/permission-denied result already reads as "present" from
// engineImagePresentFn (fail open baked into the seam itself, see
// runImageInspect's doc comment), and this composition must not add a second,
// stricter interpretation on top.
func TestEngineServeablePreflight_CouldntDetermineFailsOpen(t *testing.T) {
	stubHotswapPreflightPass(t) // both underlying seams report "no signal -> present"

	blocked, reason := EngineServeablePreflight("", "bonsai", SystemMetrics{}) // no disk signal either
	if blocked {
		t.Errorf("expected blocked=false on an undeterminable signal (fail open), got reason %q", reason)
	}
	if reason != "" {
		t.Errorf("reason = %q, want empty", reason)
	}
}

func TestEngineServeablePreflight_OrderingWeightsBeforeImage(t *testing.T) {
	// When both weights and image would block, weights_missing must win --
	// pins the cheap-first ordering (weights/disk before the docker-shelling
	// image check) rather than asserting it only by code inspection.
	origImg, origWeights := engineImagePresentFn, engineWeightsPresentFn
	engineImagePresentFn = func(string, string) bool { return false }
	engineWeightsPresentFn = func(string) bool { return false }
	t.Cleanup(func() {
		engineImagePresentFn = origImg
		engineWeightsPresentFn = origWeights
	})

	blocked, reason := EngineServeablePreflight("", "bonsai", SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 100, DiskPercent: 40})
	if !blocked {
		t.Fatalf("expected blocked=true")
	}
	if reason != "weights_missing" {
		t.Errorf("reason = %q, want %q (weights checked before image)", reason, "weights_missing")
	}
}

// --- DiskMetricsOnly --------------------------------------------------------

// TestDiskMetricsOnly_ReturnsUsableDiskFields is a light smoke test: it can't
// control what the real "/" filesystem reports, so it only asserts the
// populated fields are internally consistent (a real read succeeded) rather
// than pinning specific numbers.
func TestDiskMetricsOnly_ReturnsUsableDiskFields(t *testing.T) {
	got := DiskMetricsOnly()
	if got.DiskTotalGB <= 0 {
		t.Skip("no disk usage signal available in this environment")
	}
	if got.DiskAvailableGB < 0 {
		t.Errorf("DiskAvailableGB = %v, want >= 0", got.DiskAvailableGB)
	}
	if got.DiskPercent < 0 || got.DiskPercent > 100 {
		t.Errorf("DiskPercent = %v, want within [0,100]", got.DiskPercent)
	}
}

// --- digest-pinned images (citadel-cli#2233) --------------------------------

func TestImagePinnedByDigest(t *testing.T) {
	cases := map[string]bool{
		"ghcr.io/ggml-org/llama.cpp:server-cuda-b13004@sha256:" + strings.Repeat("a", 64): true,
		"ghcr.io/ggml-org/llama.cpp:server-cuda":                                          false,
		"localhost/citadel-bonsai:local":                                                  false,
		"localhost/x:local@sha256:" + strings.Repeat("a", 64):                             false,
	}
	for ref, want := range cases {
		if got := imagePinnedByDigest(ref); got != want {
			t.Errorf("imagePinnedByDigest(%q) = %v, want %v", ref, got, want)
		}
	}
}

// stubInspect replaces runImageInspect with a fake that reports present only
// for refs in have, and records every ref asked about.
func stubInspect(t *testing.T, have ...string) *[]string {
	t.Helper()
	var asked []string
	orig := runImageInspect
	runImageInspect = func(_, ref string) bool {
		asked = append(asked, ref)
		for _, h := range have {
			if h == ref {
				return true
			}
		}
		return false
	}
	t.Cleanup(func() { runImageInspect = orig })
	return &asked
}

// setHost pins the host the compose selection sees: goos and the NVIDIA GPU
// count (negative: unknown). It also clears the pull-failure memo and makes
// every engine non-native, so no llama-server on the test box can silently skip
// a container-image pull under test.
func setHost(t *testing.T, goos string, gpus int) {
	t.Helper()
	origOS, origGPU, origNative := hostGOOS, hostGPUCountFn, nativeEngineAvailableFn
	hostGOOS, hostGPUCountFn = goos, func() int { return gpus }
	nativeEngineAvailableFn = func(string) bool { return false }
	pullFailures.Lock()
	pullFailures.m = map[string]pullFailure{}
	pullFailures.Unlock()
	t.Cleanup(func() {
		hostGOOS, hostGPUCountFn, nativeEngineAvailableFn = origOS, origGPU, origNative
	})
}

func cudaRef() string { return engineImageRef("llamacpp") }

func cpuRef() string {
	return composeImageRef(services.SelectComposeForHost("llamacpp", "linux", func() int { return 0 }).Content)
}

// materialize writes content as <dir>/services/llamacpp.yml and returns dir.
func materialize(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services", "llamacpp.yml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func composeNaming(ref string) string {
	return "services:\n  llamacpp:\n    image: " + ref + "\n"
}

func TestHostFlavorRefsAreDistinctPins(t *testing.T) {
	if cudaRef() == cpuRef() || !imagePinnedByDigest(cudaRef()) || !imagePinnedByDigest(cpuRef()) {
		t.Fatalf("expected two distinct pinned refs, got %q and %q", cudaRef(), cpuRef())
	}
}

// An upgraded node holds only the old floating-tag image. That never satisfies
// the pin: the inspect is by the full pinned ref, and its absence is
// "pullable", not "missing", so the swap is not refused.
func TestEngineImageState_PinnedAbsentIsPullableAndOldImageDoesNotSatisfy(t *testing.T) {
	setHost(t, "linux", 1)
	pinned := cudaRef()
	floating := pinned[:strings.LastIndex(pinned[:strings.Index(pinned, "@")], ":")] + ":server-cuda"
	asked := stubInspect(t, floating) // only the old floating ref is local

	dir := materialize(t, composeNaming(pinned))
	if got := engineImageStateFor(dir, "llamacpp"); got != imagePullable {
		t.Fatalf("state = %v, want imagePullable", got)
	}
	if len(*asked) != 1 || (*asked)[0] != pinned {
		t.Errorf("inspected %v, want exactly the full pinned ref %q", *asked, pinned)
	}
	if blocked, reason := engineImageBlockedForTest(dir, "llamacpp"); blocked {
		t.Errorf("preflight blocked a pullable pinned image: %s", reason)
	}
}

func engineImageBlockedForTest(dir, name string) (bool, string) {
	origW := engineWeightsPresentFn
	engineWeightsPresentFn = func(string) bool { return true }
	defer func() { engineWeightsPresentFn = origW }()
	return EngineServeablePreflight(dir, name, SystemMetrics{})
}

func TestEngineImageState_PinnedPresent(t *testing.T) {
	setHost(t, "linux", 1)
	stubInspect(t, cudaRef())
	if got := engineImageStateFor("", "llamacpp"); got != imagePresent {
		t.Errorf("state = %v, want imagePresent", got)
	}
}

// A non-pinned image (bonsai builds locally) that is absent is still a miss.
func TestEngineImageState_UnpinnedAbsentStaysMissing(t *testing.T) {
	setHost(t, "linux", 1)
	stubInspect(t)
	if got := engineImageStateFor("", "bonsai"); got != imageMissing {
		t.Errorf("state = %v, want imageMissing", got)
	}
	if blocked, reason := engineImageBlockedForTest("", "bonsai"); !blocked || reason != "image_missing" {
		t.Errorf("preflight = %v %q, want blocked image_missing", blocked, reason)
	}
}

// A kept or hand-edited file naming a floating tag is not pullable.
func TestEngineImageState_FloatingTagInMaterializedFileIsMissing(t *testing.T) {
	setHost(t, "linux", 1)
	asked := stubInspect(t)
	dir := materialize(t, composeNaming("ghcr.io/ggml-org/llama.cpp:server-cuda"))
	if got := engineImageStateFor(dir, "llamacpp"); got != imageMissing {
		t.Errorf("state = %v, want imageMissing", got)
	}
	if len(*asked) != 1 || (*asked)[0] != "ghcr.io/ggml-org/llama.cpp:server-cuda" {
		t.Errorf("inspected %v", *asked)
	}
}

// A GPU-less Linux host runs the CPU template, so that is the ref inspected
// and pulled, never the CUDA one.
func TestSwapImage_CPUHostInspectsAndPullsCPURef(t *testing.T) {
	setHost(t, "linux", 0)
	asked := stubInspect(t)
	var pulled []string
	orig := runImagePull
	t.Cleanup(func() { runImagePull = orig })
	runImagePull = func(_ context.Context, _, ref string) error { pulled = append(pulled, ref); return nil }

	// No materialized file: the host selection decides.
	if err := EnsureEngineImagePulled(context.Background(), t.TempDir(), "llamacpp"); err != nil {
		t.Fatal(err)
	}
	// A materialized CPU template decides the same.
	cpuTemplate := services.SelectComposeForHost("llamacpp", "linux", func() int { return 0 }).Content
	if err := EnsureEngineImagePulled(context.Background(), materialize(t, cpuTemplate), "llamacpp"); err != nil {
		t.Fatal(err)
	}
	for _, r := range append(append([]string{}, *asked...), pulled...) {
		if r != cpuRef() {
			t.Errorf("touched %q, want only the CPU ref %q", r, cpuRef())
		}
	}
	if len(pulled) != 2 {
		t.Errorf("pulled %v, want two CPU pulls", pulled)
	}
}

func TestSwapImage_GPUHostUsesCUDARef(t *testing.T) {
	setHost(t, "linux", 2)
	if got := effectiveEngineImageRef(t.TempDir(), "llamacpp"); got != cudaRef() {
		t.Errorf("ref = %q, want %q", got, cudaRef())
	}
}

// A materialized file naming a different pinned ref wins over the template,
// on either kind of host.
func TestSwapImage_MaterializedFileWins(t *testing.T) {
	other := "registry.example/engine:t@sha256:" + strings.Repeat("c", 64)
	dir := materialize(t, composeNaming(other))
	for _, gpus := range []int{0, 1, -1} {
		setHost(t, "linux", gpus)
		if got := effectiveEngineImageRef(dir, "llamacpp"); got != other {
			t.Errorf("gpus=%d: ref = %q, want %q", gpus, got, other)
		}
	}
}

// A known template of the other GPU flavor is rewritten by the start, so the
// ref follows the host selection; unknown GPU evidence preserves the file.
func TestSwapImage_KnownOtherFlavorFollowsHost(t *testing.T) {
	cudaTemplate := services.ServiceMap["llamacpp"]
	cpuTemplate := services.SelectComposeForHost("llamacpp", "linux", func() int { return 0 }).Content
	if !services.KnownComposeHashes["llamacpp"][fmt.Sprintf("%x", sha256.Sum256([]byte(cudaTemplate)))] {
		t.Skip("current CUDA template is not a known hash on this build")
	}
	cudaDir, cpuDir := materialize(t, cudaTemplate), materialize(t, cpuTemplate)

	setHost(t, "linux", 0)
	if got := effectiveEngineImageRef(cudaDir, "llamacpp"); got != cpuRef() {
		t.Errorf("CUDA file on a CPU host: ref = %q, want the CPU ref", got)
	}
	setHost(t, "linux", 1)
	if got := effectiveEngineImageRef(cpuDir, "llamacpp"); got != cudaRef() {
		t.Errorf("CPU file on a GPU host: ref = %q, want the CUDA ref", got)
	}
	setHost(t, "linux", -1)
	// The CPU template with unknown evidence exercises the keep-existing
	// (PreserveExisting) branch: it must keep the file's own CPU ref, not be
	// rewritten to the CUDA one.
	if got := effectiveEngineImageRef(cpuDir, "llamacpp"); got != cpuRef() {
		t.Errorf("unknown GPU evidence must keep the CPU file's own ref, got %q", got)
	}
}

// A CUDA pull failure cannot fail a swap that runs the CPU image.
func TestSwapImage_CUDAPullFailureDoesNotAffectCPUSwap(t *testing.T) {
	setHost(t, "linux", 0)
	stubInspect(t) // nothing local
	orig := runImagePull
	t.Cleanup(func() { runImagePull = orig })
	runImagePull = func(_ context.Context, _, ref string) error {
		if ref == cudaRef() {
			return errors.New("cuda registry unreachable")
		}
		return nil
	}
	if err := EnsureEngineImagePulled(context.Background(), t.TempDir(), "llamacpp"); err != nil {
		t.Errorf("a CPU host failed on the CUDA image: %v", err)
	}
	// And with the CPU image already local nothing is pulled at all.
	stubInspect(t, cpuRef())
	runImagePull = func(context.Context, string, string) error { t.Error("unexpected pull"); return nil }
	if err := EnsureEngineImagePulled(context.Background(), t.TempDir(), "llamacpp"); err != nil {
		t.Error(err)
	}
}

func TestEnsureEngineImagePulled(t *testing.T) {
	setHost(t, "linux", 1)
	pinned := cudaRef()
	origPull := runImagePull
	t.Cleanup(func() { runImagePull = origPull })

	t.Run("absent pinned image is pulled by its full ref", func(t *testing.T) {
		setHost(t, "linux", 1)
		stubInspect(t)
		var pulled []string
		runImagePull = func(_ context.Context, _, ref string) error { pulled = append(pulled, ref); return nil }
		if err := EnsureEngineImagePulled(context.Background(), "", "llamacpp"); err != nil {
			t.Fatal(err)
		}
		if len(pulled) != 1 || pulled[0] != pinned {
			t.Errorf("pulled %v, want [%s]", pulled, pinned)
		}
	})
	t.Run("pull failure is returned", func(t *testing.T) {
		setHost(t, "linux", 1)
		stubInspect(t)
		runImagePull = func(context.Context, string, string) error { return errors.New("pull access denied") }
		err := EnsureEngineImagePulled(context.Background(), "", "llamacpp")
		if err == nil || !strings.Contains(err.Error(), "pull access denied") {
			t.Errorf("err = %v, want the pull failure", err)
		}
	})
	t.Run("present image is not pulled", func(t *testing.T) {
		setHost(t, "linux", 1)
		stubInspect(t, pinned)
		runImagePull = func(context.Context, string, string) error { t.Error("unexpected pull"); return nil }
		if err := EnsureEngineImagePulled(context.Background(), "", "llamacpp"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unpinned absent image is not pulled", func(t *testing.T) {
		setHost(t, "linux", 1)
		stubInspect(t)
		runImagePull = func(context.Context, string, string) error { t.Error("unexpected pull"); return nil }
		if err := EnsureEngineImagePulled(context.Background(), "", "bonsai"); err != nil {
			t.Fatal(err)
		}
	})
}

// A failed pull of one ref is remembered, so the next request gets the same
// error without another pull; the memo expires and a success clears it.
func TestEnsureEngineImagePulled_FailureBackoff(t *testing.T) {
	setHost(t, "linux", 1)
	stubInspect(t)
	origPull, origNow := runImagePull, pullNow
	t.Cleanup(func() { runImagePull, pullNow = origPull, origNow })
	now := time.Unix(1_000_000, 0)
	pullNow = func() time.Time { return now }
	calls := 0
	var fail error = errors.New("registry down")
	runImagePull = func(context.Context, string, string) error { calls++; return fail }

	for i := 0; i < 3; i++ {
		err := EnsureEngineImagePulled(context.Background(), "", "llamacpp")
		if err == nil || !strings.Contains(err.Error(), "registry down") {
			t.Fatalf("attempt %d: err = %v", i, err)
		}
	}
	if calls != 1 {
		t.Errorf("pulls = %d, want 1 within the cooldown", calls)
	}
	now = now.Add(imagePullCooldown + time.Second)
	fail = nil
	if err := EnsureEngineImagePulled(context.Background(), "", "llamacpp"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Errorf("pulls = %d, want a retry after the cooldown", calls)
	}
	runImagePull = func(context.Context, string, string) error { calls++; return errors.New("again") }
	_ = EnsureEngineImagePulled(context.Background(), "", "llamacpp")
	if calls != 3 {
		t.Errorf("a success must clear the memo; pulls = %d", calls)
	}
}

func TestTailBufferKeepsOnlyTheTail(t *testing.T) {
	b := &tailBuffer{max: 8}
	for _, chunk := range []string{"abc", "defg", "hijklmnopqrstuvwxyz", "1", "23"} {
		if n, err := b.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
		if len(b.buf) > 8 {
			t.Fatalf("buffer grew to %d", len(b.buf))
		}
	}
	if got := string(b.buf); got != "vwxyz123" {
		t.Errorf("tail = %q, want vwxyz123", got)
	}
}

// A real engine binary that fails the pull: the error carries its output.
func TestDefaultRunImagePull_FailureCarriesOutput(t *testing.T) {
	bin := writeFakeCommand(t, t.TempDir(), "fake-docker", "denied: requested access to the resource is denied", 1)
	err := defaultRunImagePull(context.Background(), bin, "example.invalid/x:t@sha256:"+strings.Repeat("b", 64))
	if err == nil || !strings.Contains(err.Error(), "requested access") {
		t.Errorf("err = %v, want it to carry the engine output", err)
	}
	okBin := writeFakeCommand(t, t.TempDir(), "fake-docker", "", 0)
	if err := defaultRunImagePull(context.Background(), okBin, "r"); err != nil {
		t.Errorf("successful pull returned %v", err)
	}
}

// --- follow-ups from the citadel-cli#2236 final review ---------------------

// writeSwapManifest writes <dir>/citadel.yaml with the given services list.
func writeSwapManifest(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "citadel.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A canonical compose file that exists but cannot be trusted (symlink,
// non-regular, oversized, unreadable) must fail open to no pull signal, never
// fall back to the host template and pull an image the start will not run.
func TestSwapImage_UnusableCanonicalComposeFailsOpen(t *testing.T) {
	setHost(t, "linux", 1)
	stubInspect(t)
	origPull := runImagePull
	t.Cleanup(func() { runImagePull = origPull })
	runImagePull = func(context.Context, string, string) error {
		t.Error("an unusable compose file must not trigger a pull")
		return nil
	}

	for _, tc := range []struct {
		name     string
		manifest bool
		setup    func(t *testing.T, dir string)
	}{
		{
			name: "symlink",
			setup: func(t *testing.T, dir string) {
				target := filepath.Join(dir, "real.yml")
				if err := os.WriteFile(target, []byte(composeNaming(cudaRef())), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(dir, "services", "llamacpp.yml")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// The manifest names the canonical path itself, so the check must
			// still Lstat that path (not its symlink target) and fail open.
			name:     "symlinked canonical with manifest",
			manifest: true,
			setup: func(t *testing.T, dir string) {
				target := filepath.Join(dir, "real.yml")
				if err := os.WriteFile(target, []byte(composeNaming(cudaRef())), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(dir, "services", "llamacpp.yml")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "directory",
			setup: func(t *testing.T, dir string) {
				if err := os.MkdirAll(filepath.Join(dir, "services", "llamacpp.yml"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "oversized",
			setup: func(t *testing.T, dir string) {
				data := []byte(strings.Repeat("x", maxComposeFileBytes+1))
				if err := os.WriteFile(filepath.Join(dir, "services", "llamacpp.yml"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unreadable",
			setup: func(t *testing.T, dir string) {
				if os.Geteuid() == 0 {
					t.Skip("root can read a mode-000 file")
				}
				path := filepath.Join(dir, "services", "llamacpp.yml")
				if err := os.WriteFile(path, []byte(composeNaming(cudaRef())), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0o000); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "services"), 0o755); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, dir)
			if tc.manifest {
				writeSwapManifest(t, dir, "services:\n  - name: llamacpp\n    compose_file: services/llamacpp.yml\n")
			}
			if got := effectiveEngineImageRef(dir, "llamacpp"); got != "" {
				t.Errorf("ref = %q, want no pull signal", got)
			}
			if err := EnsureEngineImagePulled(context.Background(), dir, "llamacpp"); err != nil {
				t.Fatalf("unusable file must not be pullable: %v", err)
			}
		})
	}
}

// A manifest compose_file outside services/<name>.yml is what the start runs,
// so the check and pull must read it rather than the canonical file.
func TestSwapImage_ManifestComposeFileWins(t *testing.T) {
	setHost(t, "linux", 1)
	stubInspect(t)
	other := "registry.example/engine:t@sha256:" + strings.Repeat("c", 64)

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "custom"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "custom", "llama.yml"), []byte(composeNaming(other)), 0o600); err != nil {
		t.Fatal(err)
	}
	// A competing canonical file must not win over the manifest's compose_file.
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	canonical := "registry.example/canonical:t@sha256:" + strings.Repeat("d", 64)
	if err := os.WriteFile(filepath.Join(dir, "services", "llamacpp.yml"), []byte(composeNaming(canonical)), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSwapManifest(t, dir, "services:\n  - name: llamacpp\n    compose_file: custom/llama.yml\n")

	if got := effectiveEngineImageRef(dir, "llamacpp"); got != other {
		t.Fatalf("ref = %q, want the manifest compose_file ref %q", got, other)
	}

	var pulled []string
	origPull := runImagePull
	t.Cleanup(func() { runImagePull = origPull })
	runImagePull = func(_ context.Context, _, ref string) error {
		pulled = append(pulled, ref)
		return nil
	}
	if err := EnsureEngineImagePulled(context.Background(), dir, "llamacpp"); err != nil {
		t.Fatal(err)
	}
	if len(pulled) != 1 || pulled[0] != other {
		t.Errorf("pulled %v, want [%s]", pulled, other)
	}
}

// An engine that resolves to a native binary pulls no container image; a
// manifest pinned to type: docker still does.
func TestSwapImage_NativeEngineSkipsPull(t *testing.T) {
	setHost(t, "linux", 1)
	prevNative := nativeEngineAvailableFn
	nativeEngineAvailableFn = func(name string) bool { return name == "llamacpp" }
	t.Cleanup(func() { nativeEngineAvailableFn = prevNative })

	stubInspect(t)
	origPull := runImagePull
	t.Cleanup(func() { runImagePull = origPull })

	dir := t.TempDir()
	writeSwapManifest(t, dir, "services:\n  - name: llamacpp\n")
	runImagePull = func(context.Context, string, string) error {
		t.Error("a native engine must not pull a container image")
		return nil
	}
	if got := effectiveEngineImageRef(dir, "llamacpp"); got != "" {
		t.Errorf("native engine ref = %q, want none", got)
	}
	if err := EnsureEngineImagePulled(context.Background(), dir, "llamacpp"); err != nil {
		t.Fatal(err)
	}

	// Explicit type: docker overrides native auto-detection, so the pinned
	// image is pulled.
	writeSwapManifest(t, dir, "services:\n  - name: llamacpp\n    type: docker\n")
	var pulled []string
	runImagePull = func(_ context.Context, _, ref string) error {
		pulled = append(pulled, ref)
		return nil
	}
	if err := EnsureEngineImagePulled(context.Background(), dir, "llamacpp"); err != nil {
		t.Fatal(err)
	}
	if len(pulled) != 1 || pulled[0] != cudaRef() {
		t.Errorf("pulled %v, want [%s]", pulled, cudaRef())
	}
}

// type: native pins a native start even when the engine's binary is not on
// PATH, so no container image is pulled.
func TestSwapImage_NativeTypeSkipsPull(t *testing.T) {
	setHost(t, "linux", 1) // nativeEngineAvailableFn reports "not on PATH"
	stubInspect(t)
	origPull := runImagePull
	t.Cleanup(func() { runImagePull = origPull })
	runImagePull = func(context.Context, string, string) error {
		t.Error("type: native must not pull a container image")
		return nil
	}

	dir := t.TempDir()
	writeSwapManifest(t, dir, "services:\n  - name: llamacpp\n    type: native\n")
	if got := effectiveEngineImageRef(dir, "llamacpp"); got != "" {
		t.Errorf("type: native ref = %q, want none", got)
	}
	if err := EnsureEngineImagePulled(context.Background(), dir, "llamacpp"); err != nil {
		t.Fatal(err)
	}
}

// A multi-service hand-edit must resolve the engine's own service by name, not
// whichever map entry happens to iterate first.
func TestComposeImageRef_PicksEngineServiceByName(t *testing.T) {
	content := "services:\n  alpha:\n    image: alpha:1\n  llamacpp:\n    image: engine:2\n  zeta:\n    image: zeta:3\n"
	for i := 0; i < 20; i++ {
		if got := composeImageRef(content, "llamacpp"); got != "engine:2" {
			t.Fatalf("composeImageRef = %q, want the llamacpp service image", got)
		}
	}
	if got := composeImageRef(content, "missing"); got != "" {
		t.Errorf("composeImageRef(missing) = %q, want empty", got)
	}
	if got := composeImageRef(content); got != "alpha:1" {
		t.Errorf("composeImageRef without a name = %q, want the deterministic first service", got)
	}
}

// The heartbeat must consider an engine installed when its manifest compose_file
// (not the canonical services/<name>.yml) exists, and read the model from that
// file's sibling env, matching what the start will run.
func TestCollectInstalledEngines_ManifestComposeFileAdvertised(t *testing.T) {
	stubHotswapPreflightPass(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "models"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models", "llama.yml"), []byte("services: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "models", "llama.env"), []byte("LLAMACPP_MODEL=some-file.gguf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSwapManifest(t, dir, "services:\n  - name: llamacpp\n    compose_file: models/llama.yml\n")

	c := NewCollector(CollectorConfig{ConfigDir: dir, ModelHotswap: true})
	engines := c.collectInstalledEngines(map[string]struct{}{}, map[string]struct{}{}, SystemMetrics{})
	var found *ServiceInfo
	for i := range engines {
		if engines[i].Name == "llamacpp" {
			found = &engines[i]
		}
	}
	if found == nil {
		t.Fatalf("manifest compose_file engine was not advertised: %+v", engines)
	}
	if len(found.Models) != 1 || found.Models[0] != "some-file.gguf" {
		t.Errorf("Models = %v, want the sibling env selection", found.Models)
	}
}

// A manifest compose_file that escapes the config dir is rejected, and the
// canonical file must not stand in for it: the start would not run it.
func TestCollectInstalledEngines_EscapingComposeFileNotAdvertised(t *testing.T) {
	stubHotswapPreflightPass(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "services"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services", "llamacpp.yml"), []byte(composeNaming(cudaRef())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "services", "llamacpp.env"), []byte("LLAMACPP_MODEL=some-file.gguf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSwapManifest(t, dir, "services:\n  - name: llamacpp\n    compose_file: ../outside.yml\n")

	c := NewCollector(CollectorConfig{ConfigDir: dir, ModelHotswap: true})
	engines := c.collectInstalledEngines(map[string]struct{}{}, map[string]struct{}{}, SystemMetrics{})
	for _, e := range engines {
		if e.Name == "llamacpp" {
			t.Fatalf("a rejected compose_file must not fall back to the canonical file: %+v", e)
		}
	}
}
