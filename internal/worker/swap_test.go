package worker

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/status"
)

// mockSwapController is a scriptable SwapController for unit tests.
type mockSwapController struct {
	mu sync.Mutex

	resident   map[string]bool // backend -> currently running
	candidates []status.PreemptCandidate
	freeVRAM   uint64
	haveVRAM   bool

	startGate chan struct{} // if non-nil, Start blocks until closed
	startErr  error

	startCount int
	started    []string // backends passed to Start (in order)
	models     []string // models passed to Start (in order, parallel to started)
	stopped    []string // names passed to StopNonDurable

	readyAfterStart bool // Ready returns true once the backend has been started

	// measuredVRAM, when non-zero, is what MeasuredVRAM reports (ok=true) for
	// ANY backend once ready. Zero means "no measurement available" (ok=false),
	// matching a real node with no footprint signal.
	measuredVRAM uint64
}

func newMockController() *mockSwapController {
	return &mockSwapController{
		resident: map[string]bool{},
		haveVRAM: true,
		freeVRAM: 1 << 40, // 1TiB free by default => fits without eviction
	}
}

func (m *mockSwapController) Resident(_ context.Context, backend string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resident[backend]
}

func (m *mockSwapController) PreemptInputs(_ context.Context, exclude string) ([]status.PreemptCandidate, uint64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]status.PreemptCandidate, 0, len(m.candidates))
	for _, c := range m.candidates {
		if c.Name != exclude {
			out = append(out, c)
		}
	}
	return out, m.freeVRAM, m.haveVRAM
}

func (m *mockSwapController) StopNonDurable(name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopped = append(m.stopped, name)
	// Freeing a candidate's VRAM: remove it and credit its bytes.
	for i, c := range m.candidates {
		if c.Name == name {
			m.freeVRAM += c.VRAMBytes
			m.candidates = append(m.candidates[:i], m.candidates[i+1:]...)
			break
		}
	}
	return nil
}

func (m *mockSwapController) Start(_ context.Context, backend, model string) error {
	// Count the ATTEMPT before any gate, so an in-flight (blocked) swap is still
	// observable as a started swap.
	m.mu.Lock()
	m.startCount++
	m.started = append(m.started, backend)
	m.models = append(m.models, model)
	gate := m.startGate
	startErr := m.startErr
	m.mu.Unlock()

	if gate != nil {
		<-gate
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if startErr != nil {
		return startErr
	}
	if m.readyAfterStart {
		m.resident[backend] = true
	}
	return nil
}

func (m *mockSwapController) Ready(_ context.Context, backend string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resident[backend]
}

func (m *mockSwapController) MeasuredVRAM(_ context.Context, _ string) (uint64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.measuredVRAM == 0 {
		return 0, false
	}
	return m.measuredVRAM, true
}

// newTestManager builds a manager with fast, deterministic timing.
//
// preflight defaults to an always-pass stub (citadel-cli#956): the real
// default (status.EngineServeablePreflight) shells out to docker and reads
// ~/citadel-cache, neither of which the mockSwapController-based tests in
// this package set up or want to depend on -- exactly the same reason
// mockSwapController exists instead of a real SwapController. Tests that
// specifically exercise the preflight override m.preflight themselves (see
// swap_preflight_test.go).
func newTestManager(ctrl SwapController) *SwapManager {
	m := NewSwapManager(ctrl)
	m.waitBudget = 40 * time.Millisecond
	m.minResidency = time.Minute
	m.backgroundMax = 2 * time.Second
	m.readyPoll = 2 * time.Millisecond
	m.preflight = func(string, status.SystemMetrics) (bool, string) { return false, "" }
	// citadel-cli#2233: never run a real image pull from a unit test.
	m.ensureImage = func(context.Context, string) error { return nil }
	// citadel-cli#835: default to "no mapping" (unknown) rather than the real
	// status.EngineCacheDirSize, which would stat this machine's actual
	// ~/citadel-cache for any test backend that happens to collide with a
	// real services.EngineCacheDirs entry (e.g. "vllm"). Tests that exercise
	// the Pulled signal override this field directly with their own stub.
	m.cacheDirSize = func(string) (int64, bool) { return 0, false }
	return m
}

func (m *mockSwapController) startCountVal() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startCount
}

func (m *mockSwapController) stoppedNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.stopped...)
}

// --- tests ---

func TestEnsureResident_AlreadyResident_ServesImmediately(t *testing.T) {
	ctrl := newMockController()
	ctrl.resident["bonsai"] = true
	m := newTestManager(ctrl)

	out, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Ready {
		t.Fatalf("expected Ready=true when engine already resident")
	}
	if ctrl.startCountVal() != 0 {
		t.Fatalf("expected no Start call for a resident engine, got %d", ctrl.startCountVal())
	}
}

func TestEnsureResident_SwapCompletesInBudget_Serves(t *testing.T) {
	ctrl := newMockController()
	ctrl.readyAfterStart = true // becomes ready as soon as Start runs
	m := newTestManager(ctrl)
	m.waitBudget = 2 * time.Second // generous so the fast swap finishes in budget

	out, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Ready {
		t.Fatalf("expected Ready=true after a fast swap")
	}
}

func TestEnsureResident_SwapTooSlow_ReturnsWarming(t *testing.T) {
	ctrl := newMockController()
	ctrl.readyAfterStart = false // never becomes ready
	m := newTestManager(ctrl)

	out, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Ready {
		t.Fatalf("expected Ready=false (warming) when swap exceeds budget")
	}
	if out.ETASeconds < warmingRetryAfter {
		t.Fatalf("expected ETA >= retry_after floor, got %d", out.ETASeconds)
	}
}

func TestEnsureResident_DifferentModelInFlight_WarmsAndStartsNoSecondSwap(t *testing.T) {
	ctrl := newMockController()
	ctrl.startGate = make(chan struct{}) // hold the first swap open
	m := newTestManager(ctrl)
	m.backgroundMax = 5 * time.Second

	// First miss: starts a swap that blocks in Start, so inflight stays set.
	out1, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out1.Ready {
		t.Fatalf("expected first miss to warm while swap is in flight")
	}
	// The node IS loading the requested model here (freshly started, own
	// backend) so WarmingFor should name it (citadel-cli#681).
	if out1.WarmingFor != "Bonsai-27B" {
		t.Fatalf("expected WarmingFor=%q for the model actually being loaded, got %q", "Bonsai-27B", out1.WarmingFor)
	}

	// Second miss for a DIFFERENT model while the first is in flight.
	out2, err := m.EnsureResident(context.Background(), "unlimited-ocr", "baidu/Unlimited-OCR")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out2.Ready {
		t.Fatalf("expected second (different-model) miss to warm, not serve")
	}
	if got := ctrl.startCountVal(); got != 1 {
		t.Fatalf("expected exactly ONE swap started (no thrash), got %d", got)
	}
	// citadel-cli#681: WarmingFor must name the BLOCKING model ("Bonsai-27B",
	// the one actually loading), never the requested model
	// ("baidu/Unlimited-OCR", whose load has not begun) — that is exactly the
	// discriminator that lets a caller tell "loading yours" apart from "busy
	// with someone else's".
	if out2.WarmingFor != "Bonsai-27B" {
		t.Fatalf("expected WarmingFor to name the blocking backend's model %q, got %q", "Bonsai-27B", out2.WarmingFor)
	}
	if out2.WarmingFor == "baidu/Unlimited-OCR" {
		t.Fatalf("WarmingFor must not equal the requested model when a DIFFERENT swap is blocking it")
	}
	// ETASeconds must still be the honest combined wait (citadel-cli#680),
	// unchanged by this fix.
	if out2.ETASeconds < warmingRetryAfter {
		t.Fatalf("expected blocked ETA >= retry_after floor, got %d", out2.ETASeconds)
	}

	close(ctrl.startGate) // let the first swap proceed and exit
}

func TestSwap_MinResidencyFloor_DoesNotEvictRecentlyReady(t *testing.T) {
	ctrl := newMockController()
	ctrl.haveVRAM = true
	ctrl.freeVRAM = 0 // full GPU: a swap MUST evict to fit
	// A candidate large enough that evicting it WOULD free enough for bonsai's
	// provisioning budget (~21.5GB) — so the only thing blocking the swap is the
	// min-residency floor, not a genuine VRAM shortfall.
	ctrl.candidates = []status.PreemptCandidate{
		{Name: "unlimited-ocr", VRAMBytes: 23 << 30, Idle: true},
	}
	m := newTestManager(ctrl)
	// unlimited-ocr became ready 5s ago; the 60s floor protects it.
	m.readyAt["unlimited-ocr"] = m.now().Add(-5 * time.Second)

	out, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
	if err != nil {
		t.Fatalf("expected no hard error (transient min-residency block), got %v", err)
	}
	if out.Ready {
		t.Fatalf("expected warming while the only candidate is within min-residency")
	}
	// Give the background op a moment to finish its (no-op) plan.
	time.Sleep(50 * time.Millisecond)
	if names := ctrl.stoppedNames(); len(names) != 0 {
		t.Fatalf("expected NO eviction within min-residency, got %v", names)
	}
}

func TestSwap_CannotFitPinned_HardError(t *testing.T) {
	ctrl := newMockController()
	ctrl.haveVRAM = true
	ctrl.freeVRAM = 0
	ctrl.candidates = []status.PreemptCandidate{
		{Name: "unlimited-ocr", VRAMBytes: 12 << 30, Idle: true, Pinned: true},
	}
	m := newTestManager(ctrl)
	m.waitBudget = 2 * time.Second // let the swap finish so the error surfaces

	_, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B")
	if err == nil {
		t.Fatalf("expected a hard error when the only VRAM holder is pinned")
	}
}

func TestEnsureResident_BackgroundSwapSurvivesJobCancellation(t *testing.T) {
	ctrl := newMockController()
	ctrl.readyAfterStart = true
	ctrl.startGate = make(chan struct{}) // hold Start until we cancel the job ctx
	m := newTestManager(ctrl)
	m.backgroundMax = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel the job context shortly after the call begins observing.
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	out, err := m.EnsureResident(ctx, "bonsai", "Bonsai-27B")
	if err != nil {
		t.Fatalf("cancellation must not be a hard error, got %v", err)
	}
	if out.Ready {
		t.Fatalf("expected warming when the job ctx is cancelled mid-swap")
	}

	// The background swap keeps running: let Start proceed, then it should finish.
	close(ctrl.startGate)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ctrl.Resident(context.Background(), "bonsai") {
			return // background swap completed despite the cancelled job ctx
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("background swap did not complete after job-context cancellation")
}

// TestSwap_EngineStartedAt_RecordsAttemptAndClearsOnFailure is the supervisor
// half of citadel-cli#705. The readiness gate reads this record to tell a cold
// start apart from an engine that is not running, so it must exist while a start
// is in flight and must NOT survive a start that failed.
func TestSwap_EngineStartedAt_RecordsAttemptAndClearsOnFailure(t *testing.T) {
	ctrl := newMockController()
	ctrl.readyAfterStart = true
	m := newTestManager(ctrl)

	if _, known := m.EngineStartedAt("bonsai"); known {
		t.Fatal("no start should be on record before one is issued")
	}

	if _, err := m.EnsureResident(context.Background(), "bonsai", "Bonsai-27B"); err != nil {
		t.Fatalf("EnsureResident: %v", err)
	}
	waitFor(t, func() bool {
		_, known := m.EngineStartedAt("bonsai")
		return known
	}, "a start attempt must be recorded")

	// A start that fails must not linger as evidence the engine is booting.
	ctrl2 := newMockController()
	ctrl2.startErr = errors.New("compose up failed")
	m2 := newTestManager(ctrl2)
	m2.waitBudget = 2 * time.Second // let the swap finish so the error surfaces
	if _, err := m2.EnsureResident(context.Background(), "bonsai", "Bonsai-27B"); err == nil {
		t.Fatal("expected a hard error from a failed start")
	}
	if _, known := m2.EngineStartedAt("bonsai"); known {
		t.Error("a failed start must not stay on record")
	}
}

// TestSwap_EngineStartedAt_ClearedOnEviction asserts an engine we just stopped
// is no longer treated as booting.
func TestSwap_EngineStartedAt_ClearedOnEviction(t *testing.T) {
	ctrl := newMockController()
	m := newTestManager(ctrl)
	m.markStartAttempted("unlimited-ocr")
	if _, known := m.EngineStartedAt("unlimited-ocr"); !known {
		t.Fatal("start should be on record")
	}
	m.forget("unlimited-ocr")
	if _, known := m.EngineStartedAt("unlimited-ocr"); known {
		t.Error("an evicted engine must not stay on record as started")
	}
}

// waitFor polls cond until it holds or the timeout elapses.
func waitFor(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}

func TestEtaSeconds_FlooredWhenLoadOutlivesEstimate(t *testing.T) {
	m := newTestManager(newMockController())
	base := time.Now()
	m.now = func() time.Time { return base.Add(10 * time.Minute) }
	op := &swapOp{backend: "ollama", startedAt: base, loadEst: 30 * time.Second}

	if got := m.etaSeconds(op); got != warmingRetryAfter {
		t.Fatalf("eta past estimate = %d, want retry-after floor %d", got, warmingRetryAfter)
	}
	out := m.warmingOutcome(op)
	if out.ETASeconds != warmingRetryAfter || out.RetryAfterSeconds != warmingRetryAfter {
		t.Fatalf("outcome eta/retry = %d/%d, want %d/%d", out.ETASeconds, out.RetryAfterSeconds, warmingRetryAfter, warmingRetryAfter)
	}
}

func TestEtaSeconds_PrefersMeasuredLoad(t *testing.T) {
	m := newTestManager(newMockController())
	base := time.Now()
	m.now = func() time.Time { return base.Add(20 * time.Second) }
	op := &swapOp{backend: "ollama", startedAt: base, loadEst: 30 * time.Second}

	if got := m.etaSeconds(op); got != warmingRetryAfter {
		t.Fatalf("eta from estimate = %d, want floor %d", got, warmingRetryAfter)
	}
	m.mu.Lock()
	m.loadMeasured["ollama"] = 90 * time.Second
	m.mu.Unlock()
	if got := m.etaSeconds(op); got != 70 {
		t.Fatalf("eta from measured load = %d, want 70", got)
	}
}

// TestEtaSeconds_AddsImagePullAllowanceWhileFetching pins citadel-cli#2240's
// ETA half: while the swap is downloading a digest-pinned engine image, the
// quoted wait must include the pull allowance, not only the load estimate.
// Once the fetch phase ends the allowance disappears again.
func TestEtaSeconds_AddsImagePullAllowanceWhileFetching(t *testing.T) {
	m := newTestManager(newMockController())
	base := time.Now()
	m.now = func() time.Time { return base.Add(20 * time.Second) }
	op := &swapOp{backend: "ollama", startedAt: base, loadEst: 30 * time.Second}

	m.setFetching(op, true)
	want := int((30*time.Second + swapImagePullAllowance - 20*time.Second).Seconds())
	if got := m.etaSeconds(op); got != want {
		t.Fatalf("eta during fetch = %d, want %d (load + pull allowance)", got, want)
	}
	// The retry hint is paced to the quoted wait but still capped, so a caller
	// is not told to disappear for the whole download in one step.
	out := m.warmingOutcome(op)
	if out.ETASeconds != want || out.RetryAfterSeconds != warmingRetryAfterMax {
		t.Fatalf("outcome eta/retry = %d/%d, want %d/%d", out.ETASeconds, out.RetryAfterSeconds, want, warmingRetryAfterMax)
	}

	m.setFetching(op, false)
	if got := m.etaSeconds(op); got != warmingRetryAfter {
		t.Fatalf("eta after fetch = %d, want the load-only floor %d", got, warmingRetryAfter)
	}
}

func TestWarming_ETAFlooredAtRetryAfter(t *testing.T) {
	h := NewLLMInferenceHandler()
	res := h.warming("m", 0, 0, "m")
	if got, _ := res.Output["eta_seconds"].(int); got != warmingRetryAfter {
		t.Fatalf("eta_seconds = %v, want %d", res.Output["eta_seconds"], warmingRetryAfter)
	}
	res = h.warming("m", 3, 30, "m")
	if got, _ := res.Output["eta_seconds"].(int); got != 30 {
		t.Fatalf("eta_seconds = %v, want 30", res.Output["eta_seconds"])
	}
}
