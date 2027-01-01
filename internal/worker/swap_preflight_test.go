// internal/worker/swap_preflight_test.go
//
// Unit tests for citadel-cli#956: the node's own on-demand swap path fails
// fast on a genuinely unserveable engine instead of attempting a doomed pull.
// None of these depend on a real docker/podman daemon or real disk state —
// SwapManager.preflight and .diskMetrics are package-private fields stubbed
// directly, mirroring newTestManager's existing pattern of mutating fields
// after NewSwapManager (see swap_test.go).
package worker

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/status"
)

// TestSwap_PreflightBlocked_ReturnsTypedErrorNotStart asserts a blocked
// preflight fails the swap BEFORE any eviction or Start attempt, with a typed
// error the caller can distinguish from a generic failure.
func TestSwap_PreflightBlocked_ReturnsTypedErrorNotStart(t *testing.T) {
	ctrl, m := fullGPUWith(t, "vllm") // a resident engine, so a block would otherwise evict it
	m.waitBudget = 2 * time.Second
	m.preflight = func(backend string, _ status.SystemMetrics) (bool, string) {
		return true, "image_missing"
	}

	_, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
	var preflightErr *SwapPreflightBlockedError
	if !errors.As(err, &preflightErr) {
		t.Fatalf("expected a SwapPreflightBlockedError, got %v", err)
	}
	if preflightErr.Backend != "bonsai" {
		t.Errorf("Backend = %q, want bonsai", preflightErr.Backend)
	}
	if preflightErr.Reason != "image_missing" {
		t.Errorf("Reason = %q, want image_missing", preflightErr.Reason)
	}
	if ctrl.startCountVal() != 0 {
		t.Errorf("a preflight-blocked swap must not attempt Start, got %d starts", ctrl.startCountVal())
	}
	if names := ctrl.stoppedNames(); len(names) != 0 {
		t.Errorf("a preflight-blocked swap must not evict anything to make room for a doomed start, got %v", names)
	}
}

// TestSwap_PreflightBlocked_EachReasonSurfaces pins the reason strings
// EngineServeablePreflight can hand back, end to end through EnsureResident.
func TestSwap_PreflightBlocked_EachReasonSurfaces(t *testing.T) {
	for _, reason := range []string{"image_missing", "weights_missing", "disk_pressure", "gpu_unsupported", "gpu_capability_unknown"} {
		t.Run(reason, func(t *testing.T) {
			ctrl := newMockController()
			m := newTestManager(ctrl)
			m.waitBudget = 2 * time.Second
			m.preflight = func(backend string, _ status.SystemMetrics) (bool, string) {
				return true, reason
			}

			_, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
			var preflightErr *SwapPreflightBlockedError
			if !errors.As(err, &preflightErr) {
				t.Fatalf("expected a SwapPreflightBlockedError, got %v", err)
			}
			if preflightErr.Reason != reason {
				t.Errorf("Reason = %q, want %q", preflightErr.Reason, reason)
			}
			if ctrl.startCountVal() != 0 {
				t.Errorf("expected no Start attempt, got %d", ctrl.startCountVal())
			}
		})
	}
}

// TestSwap_PreflightNotBlocked_ProceedsNormally asserts a passing preflight is
// a no-op on the existing swap path: the engine starts and becomes ready
// exactly as it would have before #956.
func TestSwap_PreflightNotBlocked_ProceedsNormally(t *testing.T) {
	ctrl := newMockController()
	ctrl.readyAfterStart = true
	m := newTestManager(ctrl)
	m.waitBudget = 2 * time.Second
	m.preflight = func(backend string, _ status.SystemMetrics) (bool, string) {
		return false, ""
	}

	out, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Ready {
		t.Fatal("expected the swap to complete and report ready")
	}
	if ctrl.startCountVal() != 1 {
		t.Errorf("expected exactly one Start attempt, got %d", ctrl.startCountVal())
	}
}

// TestSwap_PreflightNotCalledOnResidentHit is the "no added latency on the hot
// path" contract: EnsureResident's resident fast path must never reach the
// preflight (or runSwap) at all — a docker-inspect on every inference request
// to an already-resident engine is exactly the cost #956 must not add.
func TestSwap_PreflightNotCalledOnResidentHit(t *testing.T) {
	ctrl := newMockController()
	ctrl.resident["bonsai"] = true
	m := newTestManager(ctrl)

	var calls int32
	m.preflight = func(backend string, _ status.SystemMetrics) (bool, string) {
		atomic.AddInt32(&calls, 1)
		return true, "image_missing" // would fail the test if ever reached
	}

	out, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Ready {
		t.Fatal("expected the resident engine to report ready immediately")
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Errorf("preflight must not be called on the resident-hit fast path, got %d calls", got)
	}
	if ctrl.startCountVal() != 0 {
		t.Errorf("a resident engine must not be (re)started, got %d starts", ctrl.startCountVal())
	}
}

// TestSwap_PreflightUsesDiskMetricsFn asserts EnsureResident feeds the
// SwapManager's own diskMetrics reading (not a full status collection) into
// the preflight, so a stubbed disk-pressure reading reaches it end to end.
//
// Uses the real composition (defaultSwapPreflight -> status.
// EngineServeablePreflight) rather than a fully-stubbed m.preflight, so this
// test actually exercises the diskMetrics wiring end to end, not just that
// some function got called -- but that means it also reaches the REAL
// engineWeightsPresentFn/engineImagePresentFn, which check ~/citadel-cache
// and shell out to docker. The backend name is deliberately an engine NOT in
// services.EngineCacheDirs/services.ServiceMap ("bonsai" IS in both): for an
// unrecognized engine both checks fail OPEN by their own documented contract
// (see EngineServeablePreflight's doc comment), so only the injected
// diskMetrics reading determines the outcome -- hermetic on a clean CI
// runner with no ~/citadel-cache and no bonsai image, unlike a real engine
// name would be (caught by review: this test used "bonsai" originally and
// passed only on a dev machine that happened to have a real bonsai GGUF
// cached).
func TestSwap_PreflightUsesDiskMetricsFn(t *testing.T) {
	ctrl := newMockController()
	m := newTestManager(ctrl)
	m.waitBudget = 2 * time.Second
	m.diskMetrics = func() status.SystemMetrics {
		return status.SystemMetrics{DiskTotalGB: 500, DiskAvailableGB: 0.1, DiskPercent: 99}
	}
	m.preflight = m.defaultSwapPreflight

	_, err := m.EnsureResident(context.Background(), "unmapped-test-engine", "some-model")
	var preflightErr *SwapPreflightBlockedError
	if !errors.As(err, &preflightErr) {
		t.Fatalf("expected a SwapPreflightBlockedError from the injected disk-pressure reading, got %v", err)
	}
	if preflightErr.Reason != "disk_pressure" {
		t.Errorf("Reason = %q, want disk_pressure", preflightErr.Reason)
	}
}

// TestSwap_LedgerRecordsPreflightBlockedRefusal mirrors
// TestSwap_LedgerRecordsRateLimitedRefusal (swap_rate_test.go): a preflight
// refusal must be recorded distinctly, not folded into a generic "failed".
func TestSwap_LedgerRecordsPreflightBlockedRefusal(t *testing.T) {
	ctrl := newMockController()
	m := newTestManager(ctrl)
	m.waitBudget = 2 * time.Second
	m.preflight = func(backend string, _ status.SystemMetrics) (bool, string) {
		return true, "weights_missing"
	}

	if _, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B"); err == nil {
		t.Fatal("expected the swap to be refused")
	}
	waitFor(t, func() bool {
		recent := m.SwapStats().Recent
		if len(recent) == 0 {
			return false
		}
		last := recent[len(recent)-1]
		return last.Backend == "bonsai" && last.Model == "Bonsai-27B" && last.Outcome == swapOutcomePreflightBlocked
	}, "the exact preflight refusal must be recorded")
	stats := m.SwapStats()
	if len(stats.Recent) == 0 {
		t.Fatal("expected a ledger record")
	}
	last := stats.Recent[len(stats.Recent)-1]
	if last.Outcome != swapOutcomePreflightBlocked {
		t.Errorf("expected outcome %q, got %q", swapOutcomePreflightBlocked, last.Outcome)
	}
	if last.Evicting() {
		t.Error("a preflight-blocked swap evicted nothing")
	}
}

// TestSwapPreflightBlockedError_Error pins the error message names both the
// backend and the reason, so a log line is actionable without decoding a
// struct.
// TestHotswap_PreflightBlocked_FailsWithReason is the handler-side half of
// #956, mirroring TestHotswap_RateLimited_FailsWithReason
// (swap_rate_test.go): a SwapPreflightBlockedError from the swapper must
// become a job FAILURE carrying the preflight's own reason, never a
// model_warming success — warming promises the model is coming soon, which is
// false for a genuinely unserveable engine.
func TestHotswap_PreflightBlocked_FailsWithReason(t *testing.T) {
	h := NewLLMInferenceHandler().WithSwapper(&fakeSwapper{
		err: &SwapPreflightBlockedError{Backend: "bonsai", Reason: "image_missing"},
	})

	job := hotswapJob()
	job.Payload["target_node"] = "synthetic-node"
	result, err := h.Execute(context.Background(), job, &MockStreamWriter{})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	if result.Status != JobStatusFailure {
		t.Fatalf("a preflight block must be a job FAILURE, got %v", result.Status)
	}
	if got, _ := result.Output["reason"].(string); got != "image_missing" {
		t.Errorf("reason = %q, want image_missing", got)
	}
	if got, _ := result.Output["status"].(string); got != "model_unavailable" {
		t.Errorf("status = %q, want model_unavailable", got)
	}
	if got, _ := result.Output["error"].(string); got == "" {
		t.Error("a refusal must carry a human-readable explanation")
	}
}

func TestSwapPreflightBlockedError_Error(t *testing.T) {
	err := &SwapPreflightBlockedError{Backend: "bonsai", Reason: "disk_pressure"}
	msg := err.Error()
	if !strings.Contains(msg, "bonsai") || !strings.Contains(msg, "disk_pressure") {
		t.Errorf("Error() = %q, want it to name both the backend and the reason", msg)
	}
}

// citadel-cli#2233: a digest-pinned image that is not pulled yet is fetched
// before anything is evicted.
func TestSwap_ImagePulledBeforeEviction(t *testing.T) {
	ctrl, m := fullGPUWith(t, "vllm")
	m.waitBudget = 2 * time.Second
	var pulled []string
	m.ensureImage = func(_ context.Context, backend string) error {
		if names := ctrl.stoppedNames(); len(names) != 0 {
			t.Errorf("image fetch ran after eviction: %v", names)
		}
		pulled = append(pulled, backend)
		return nil
	}

	if _, err := m.EnsureResident(context.Background(), "llamacpp", "m"); err != nil {
		t.Fatalf("swap failed: %v", err)
	}
	if len(pulled) != 1 || pulled[0] != "llamacpp" {
		t.Errorf("pulled = %v, want [llamacpp]", pulled)
	}
	if ctrl.startCountVal() != 1 {
		t.Errorf("starts = %d, want 1", ctrl.startCountVal())
	}
}

// TestSwap_ImageFetchPhaseIsQuotedAsPullAllowance pins the wiring half of
// citadel-cli#2240: runSwap marks the op as fetching around ensureImage, and
// the warming ETA observed during that window includes the pull allowance.
// The flag is cleared once the fetch returns, so a swap that did not need a
// pull is not left quoting the allowance.
func TestSwap_ImageFetchPhaseIsQuotedAsPullAllowance(t *testing.T) {
	ctrl := newMockController()
	ctrl.readyAfterStart = true
	m := newTestManager(ctrl)
	m.waitBudget = 2 * time.Second

	var fetchPhase bool
	var fetchETA int
	var op *swapOp
	m.ensureImage = func(context.Context, string) error {
		op = m.inflightSnapshot()
		if op == nil {
			t.Error("expected an in-flight op during the image fetch")
			return nil
		}
		fetchPhase = m.pullAllowance(op) > 0
		fetchETA = m.etaSeconds(op)
		return nil
	}

	if _, err := m.EnsureResident(context.Background(), "llamacpp", "m"); err != nil {
		t.Fatalf("swap failed: %v", err)
	}
	if !fetchPhase {
		t.Error("the swap was not marked as fetching while ensureImage ran")
	}
	if want := int(swapImagePullAllowance.Seconds()); fetchETA < want {
		t.Errorf("eta during fetch = %d, want at least the pull allowance %d", fetchETA, want)
	}
	if op == nil {
		t.Fatal("expected the swap op to be captured")
	}
	if got := m.pullAllowance(op); got != 0 {
		t.Errorf("pull allowance after the fetch = %v, want 0", got)
	}
}

// A genuine pull failure is an error on the swap result, leaves the resident
// engine alone, and never starts anything.
func TestSwap_ImagePullFailureSurfacesWithoutEvicting(t *testing.T) {
	ctrl, m := fullGPUWith(t, "vllm")
	m.waitBudget = 2 * time.Second
	m.ensureImage = func(context.Context, string) error { return errors.New("pull access denied") }

	_, err := m.EnsureResident(context.Background(), "llamacpp", "m")
	if err == nil || !strings.Contains(err.Error(), "pull access denied") {
		t.Fatalf("err = %v, want the pull failure", err)
	}
	var preflightErr *SwapPreflightBlockedError
	if errors.As(err, &preflightErr) {
		t.Errorf("a pull failure must not read as a preflight refusal: %v", err)
	}
	if ctrl.startCountVal() != 0 {
		t.Errorf("starts = %d, want 0", ctrl.startCountVal())
	}
	if names := ctrl.stoppedNames(); len(names) != 0 {
		t.Errorf("evicted %v for a swap whose image could not be fetched", names)
	}
}

// A pull that never finishes is cut off by the swap's own ceiling: the swap
// ends with an error, nothing is evicted or started, and the single-flight
// slot is free for the next swap.
func TestSwap_LongImagePullIsBoundedByTheCeiling(t *testing.T) {
	ctrl, m := fullGPUWith(t, "vllm")
	m.waitBudget = 2 * time.Second
	m.backgroundMax = 60 * time.Millisecond
	m.ensureImage = func(ctx context.Context, _ string) error {
		<-ctx.Done()
		return ctx.Err()
	}

	start := time.Now()
	_, err := m.EnsureResident(context.Background(), "llamacpp", "m")
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the ceiling to end the pull", err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("swap held for %v, want about the 60ms ceiling", time.Since(start))
	}
	if ctrl.startCountVal() != 0 || len(ctrl.stoppedNames()) != 0 {
		t.Errorf("starts=%d evicted=%v, want neither", ctrl.startCountVal(), ctrl.stoppedNames())
	}

	m.ensureImage = func(context.Context, string) error { return nil }
	if _, err := m.EnsureResident(context.Background(), "llamacpp", "m"); err != nil {
		t.Errorf("the slot was not released after the failed pull: %v", err)
	}
}
