package jobs

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"gopkg.in/yaml.v3"
)

// arbitrationManifestYAML: an LLM engine at priority 10 and lower-priority
// GPU services on one 24 GB card. type: native keeps Execute's stop branch
// hermetic (see nativeReservationTestManifestYAML in reservation_test.go):
// these synthetic names are not native services, so nothing is executed.
const arbitrationManifestYAML = `node:
  name: test-node
services:
  - name: engine
    type: native
    compose_file: ./services/engine.yml
    gpu:
      vram_mb: 20000
      priority: 10
  - name: voice
    type: native
    compose_file: ./services/voice.yml
    gpu:
      vram_mb: 6000
  - name: image
    type: native
    compose_file: ./services/image.yml
    gpu:
      vram_mb: 5000
  - name: ocr
    type: native
    compose_file: ./services/ocr.yml
    bind: loopback
    gpu:
      vram_mb: 4000
      priority: 1
      preemptible: false
`

// running builds a running service holding vramMB on the node.
func running(name string, vramMB int) status.ServiceInfo {
	return status.ServiceInfo{
		Name:   name,
		Status: status.ServiceStatusRunning,
		Footprint: &status.ServiceFootprint{
			CPUPercent: 0,
			VRAMBytes:  uint64(vramMB) * mib,
			HasGPU:     true,
		},
	}
}

// oneGPU is a fake 24 GB card with freeMB free.
func oneGPU(freeMB int, services ...status.ServiceInfo) *status.NodeStatus {
	return &status.NodeStatus{
		GPU:      []status.GPUMetrics{{Index: 0, Name: "Fake 24GB", MemoryTotalMB: 24576, MemoryFreeMB: freeMB}},
		Services: services,
	}
}

func arbitrationHandler(t *testing.T, st *status.NodeStatus) (*ServiceHandler, *fakeReservationExec) {
	t.Helper()
	h, exec := newReservationTestHandlerWithManifest(t, arbitrationManifestYAML, st)
	installFakeGPUNode(h, exec, st)
	return h, exec
}

// gpuFakeClock is the GPU transition's clock in tests: sleeping advances it, so
// every wait and backoff runs without real time passing.
type gpuFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *gpuFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *gpuFakeClock) Sleep(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// installFakeGPUNode makes st behave like a node: a stopped service leaves
// st.Services and its VRAM returns to its GPU's free memory. It also gives h
// a fake clock.
func installFakeGPUNode(h *ServiceHandler, exec *fakeReservationExec, st *status.NodeStatus) *gpuFakeClock {
	clock := &gpuFakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	h.gpuNowFn, h.gpuSleepFn = clock.Now, clock.Sleep
	var mu sync.Mutex
	h.collectStatus = func() (*status.NodeStatus, error) {
		mu.Lock()
		defer mu.Unlock()
		cp := *st
		cp.GPU = append([]status.GPUMetrics(nil), st.GPU...)
		cp.Services = append([]status.ServiceInfo(nil), st.Services...)
		return &cp, nil
	}
	h.stopServiceFn = func(name string) error {
		if err := exec.stop(name); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		kept := st.Services[:0]
		for _, s := range st.Services {
			if s.Name != name {
				kept = append(kept, s)
				continue
			}
			if s.Footprint == nil {
				continue
			}
			if len(s.Footprint.VRAMMBByGPU) > 0 {
				for idx, mb := range s.Footprint.VRAMMBByGPU {
					for i := range st.GPU {
						if st.GPU[i].Index == idx {
							st.GPU[i].MemoryFreeMB += mb
						}
					}
				}
			} else if len(st.GPU) == 1 {
				st.GPU[0].MemoryFreeMB += int(s.Footprint.VRAMBytes / mib)
			}
		}
		st.Services = kept
		return nil
	}
	return clock
}

func mustService(t *testing.T, h *ServiceHandler, name string) manifestService {
	t.Helper()
	m, err := h.loadManifest()
	if err != nil {
		t.Fatal(err)
	}
	svc, ok := h.findService(m, name)
	if !ok {
		t.Fatalf("service %s not in manifest", name)
	}
	return svc
}

func TestAdmitGPUPreemptsLowerPriorityWithoutTouchingDesiredStatus(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	handled, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err != nil || !handled {
		t.Fatalf("admitGPU = %v, %v; want handled, nil", handled, err)
	}
	if !reflect.DeepEqual(exec.stopped, []string{"voice"}) {
		t.Fatalf("stopped %v, want [voice]", exec.stopped)
	}
	voice := mustService(t, h, "voice")
	if voice.PreemptedBy != "engine" || !strings.Contains(voice.PreemptReason, "priority 10") {
		t.Fatalf("voice markers = %q / %q", voice.PreemptedBy, voice.PreemptReason)
	}
	if voice.DesiredStatus != "" {
		t.Fatalf("preemption must not write desired_status, got %q", voice.DesiredStatus)
	}
	if voice.GPU == nil || voice.GPU.VRAMMB != 6000 {
		t.Fatalf("marker write dropped the gpu block: %+v", voice.GPU)
	}
}

func TestAdmitGPUPreemptsSeveral(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(10500, running("voice", 6000), running("image", 5000)))
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(exec.stopped, []string{"voice", "image"}) {
		t.Fatalf("stopped %v, want [voice image]", exec.stopped)
	}
	for _, name := range []string{"voice", "image"} {
		if got := mustService(t, h, name).PreemptedBy; got != "engine" {
			t.Fatalf("%s preempted_by = %q", name, got)
		}
	}
}

func TestAdmitGPURefusesWithShortfallAndStopsNothing(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(2000, running("voice", 6000)))
	_, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err == nil || !strings.Contains(err.Error(), "short by 13228 MB") {
		t.Fatalf("want refusal naming 13228 MB shortfall (20000 + 1228 headroom - 2000 free - 6000 reclaimable), got %v", err)
	}
	var refused *GPUAdmissionError
	if !errors.As(err, &refused) || refused.ShortfallMB != 13228 || refused.Service != "engine" {
		t.Fatalf("want a typed GPUAdmissionError, got %#v", err)
	}
	if len(exec.stopped) != 0 {
		t.Fatalf("a refused start must stop nothing, stopped %v", exec.stopped)
	}
	if got := mustService(t, h, "voice").PreemptedBy; got != "" {
		t.Fatalf("a refused start must write no marker, got %q", got)
	}
}

func TestAdmitGPUNonPreemptibleBlocks(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(12000, running("ocr", 10000)))
	_, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err == nil || !strings.Contains(err.Error(), "ocr (not preemptible)") || !strings.Contains(err.Error(), "short by 9228 MB") {
		t.Fatalf("want refusal blocked by ocr, got %v", err)
	}
	if len(exec.stopped) != 0 {
		t.Fatalf("stopped %v", exec.stopped)
	}
}

func TestAdmitGPULowerPriorityCannotEvictHigher(t *testing.T) {
	// The preempted voice service, started again (by an operator or the
	// reconciler) while the engine still runs, is refused rather than
	// evicting the engine.
	h, exec := arbitrationHandler(t, oneGPU(3000, running("engine", 20000)))
	_, _, err := h.admitGPU(testCtx(), mustService(t, h, "voice"), 0)
	if err == nil || !strings.Contains(err.Error(), "engine (priority 10)") {
		t.Fatalf("want refusal held by engine, got %v", err)
	}
	if len(exec.stopped) != 0 {
		t.Fatalf("stopped %v", exec.stopped)
	}
}

func TestAdmitGPUWithoutGPUBlockIsNotHandled(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(0, running("voice", 6000)))
	handled, _, err := h.admitGPU(testCtx(), manifestService{Name: "plain"}, 8<<30)
	if handled || err != nil || len(exec.stopped) != 0 {
		t.Fatalf("no gpu block: handled=%v err=%v stopped=%v", handled, err, exec.stopped)
	}
}

func TestAdmitGPUUnknownInventoryAdmits(t *testing.T) {
	h, exec := arbitrationHandler(t, &status.NodeStatus{Services: []status.ServiceInfo{running("voice", 6000)}})
	handled, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if !handled || err != nil || len(exec.stopped) != 0 {
		t.Fatalf("no GPU reported: handled=%v err=%v stopped=%v", handled, err, exec.stopped)
	}
}

func TestAdmitGPUServiceOutsideManifestIsNeverPreempted(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(2000, running("stranger", 20000)))
	_, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err == nil || len(exec.stopped) != 0 {
		t.Fatalf("an unmanifested holder must block, got err=%v stopped=%v", err, exec.stopped)
	}
}

func TestAdmitGPUMultiGPUUsesPerGPUFootprint(t *testing.T) {
	voice := running("voice", 6000)
	voice.Footprint.VRAMMBByGPU = map[int]int{1: 6000}
	image := running("image", 5000) // no per-GPU split: placement unknown
	st := &status.NodeStatus{
		GPU: []status.GPUMetrics{
			{Index: 0, MemoryTotalMB: 24576, MemoryFreeMB: 4000},
			{Index: 1, MemoryTotalMB: 24576, MemoryFreeMB: 16000},
		},
		Services: []status.ServiceInfo{voice, image},
	}
	h, exec := arbitrationHandler(t, st)
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(exec.stopped, []string{"voice"}) {
		t.Fatalf("want only voice (on GPU 1) stopped, got %v", exec.stopped)
	}
}

func TestRestorePreemptedRestartsAfterRelease(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(10500, running("voice", 6000), running("image", 5000)))
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	restored, err := h.RestorePreempted(testCtx(), "engine")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored, []string{"image", "voice"}) || !reflect.DeepEqual(exec.started, []string{"image", "voice"}) {
		t.Fatalf("restored %v, started %v", restored, exec.started)
	}
	for _, name := range []string{"voice", "image"} {
		if got := mustService(t, h, name).PreemptedBy; got != "" {
			t.Fatalf("%s still tagged %q after restore", name, got)
		}
	}
	// Idempotent: nothing left to restore.
	exec.started = nil
	if again, err := h.RestorePreempted(testCtx(), "engine"); err != nil || len(again) != 0 || len(exec.started) != 0 {
		t.Fatalf("second restore: %v %v %v", again, err, exec.started)
	}
}

func TestRestorePreemptedLeavesOperatorStoppedServiceStopped(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	if err := h.setDesiredStatusInManifestFile("voice", "stopped"); err != nil {
		t.Fatal(err)
	}
	restored, err := h.RestorePreempted(testCtx(), "engine")
	if err != nil || len(restored) != 0 || len(exec.started) != 0 {
		t.Fatalf("operator-stopped voice restarted: restored=%v started=%v err=%v", restored, exec.started, err)
	}
	voice := mustService(t, h, "voice")
	if voice.DesiredStatus != "stopped" || voice.PreemptedBy != "" {
		t.Fatalf("want desired_status stopped and marker cleared, got %q / %q", voice.DesiredStatus, voice.PreemptedBy)
	}
}

func TestRestorePreemptedFailureKeepsMarker(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	exec.failStart = map[string]bool{"voice": true}
	if _, err := h.RestorePreempted(testCtx(), "engine"); err == nil {
		t.Fatal("want restore error")
	}
	if got := mustService(t, h, "voice").PreemptedBy; got != "engine" {
		t.Fatalf("failed restore must keep the marker, got %q", got)
	}
}

func TestServiceStopJobRestoresPreemptedServices(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	stop := &nexus.Job{ID: "j-stop", Type: "SERVICE_STOP", Payload: map[string]string{"service": "engine"}}
	if _, err := h.Execute(testCtx(), stop); err != nil {
		t.Fatalf("SERVICE_STOP: %v", err)
	}
	if !reflect.DeepEqual(exec.started, []string{"voice"}) {
		t.Fatalf("stopping the engine must restart voice, started %v", exec.started)
	}
	if got := mustService(t, h, "engine").DesiredStatus; got != "stopped" {
		t.Fatalf("engine desired_status = %q, want stopped", got)
	}
}

func TestServiceStopJobOnVictimMakesItOperatorStopped(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	// The operator stops the (already preempted) voice service.
	stopVoice := &nexus.Job{ID: "j-stop-voice", Type: "SERVICE_STOP", Payload: map[string]string{"service": "voice"}}
	if _, err := h.Execute(testCtx(), stopVoice); err != nil {
		t.Fatal(err)
	}
	voice := mustService(t, h, "voice")
	if voice.PreemptedBy != "" || voice.DesiredStatus != "stopped" {
		t.Fatalf("operator stop: marker %q, desired_status %q", voice.PreemptedBy, voice.DesiredStatus)
	}
	stopEngine := &nexus.Job{ID: "j-stop-engine", Type: "SERVICE_STOP", Payload: map[string]string{"service": "engine"}}
	if _, err := h.Execute(testCtx(), stopEngine); err != nil {
		t.Fatal(err)
	}
	if len(exec.started) != 0 {
		t.Fatalf("operator-stopped voice was restarted: %v", exec.started)
	}
}

func TestGPURequirementMBFallbacks(t *testing.T) {
	if got := gpuRequirementMB(manifestService{Name: "x", GPU: &status.GPURequirement{VRAMMB: 1234}}, 8<<30); got != 1234 {
		t.Fatalf("vram_mb wins, got %d", got)
	}
	if got := gpuRequirementMB(manifestService{Name: "x", GPU: &status.GPURequirement{}}, 3*mib+1); got != 4 {
		t.Fatalf("payload bytes round up to MB, got %d", got)
	}
	if got, want := gpuRequirementMB(manifestService{Name: "vllm", GPU: &status.GPURequirement{}}, 0), status.EngineVRAMEstimateMB("vllm"); got != want || want <= 0 {
		t.Fatalf("engine estimate fallback = %d, want %d", got, want)
	}
	if got := gpuRequirementMB(manifestService{Name: "unknown-thing", GPU: &status.GPURequirement{}}, 0); got != 0 {
		t.Fatalf("unknown requirement = %d, want 0", got)
	}
}

func TestNeverPreemptSetIncludesPreemptibleFalse(t *testing.T) {
	var m serviceManifest
	if err := yaml.Unmarshal([]byte(arbitrationManifestYAML+"pinned_services:\n  - image\n"), &m); err != nil {
		t.Fatal(err)
	}
	got := m.neverPreemptSet()
	if !got["ocr"] || !got["image"] || got["voice"] || got["engine"] {
		t.Fatalf("neverPreemptSet = %v", got)
	}
}

func TestGPUArbitrationStatesReportPreemption(t *testing.T) {
	h, _ := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	states, err := h.GPUArbitrationStates()
	if err != nil {
		t.Fatal(err)
	}
	engineRunning := running("engine", 19500)
	engineRunning.Footprint.VRAMMBByGPU = map[int]int{0: 19500}
	states = status.AttachGPUUsage(states, []status.ServiceInfo{engineRunning})
	byName := map[string]status.GPUServiceState{}
	for _, s := range states {
		byName[s.Name] = s
	}
	if e := byName["engine"]; !e.Running || e.Priority != 10 || e.VRAMReservedMB != 20000 || e.VRAMUsedMB != 19500 || e.VRAMMBByGPU[0] != 19500 {
		t.Fatalf("engine state %+v", e)
	}
	if v := byName["voice"]; v.Running || v.PreemptedBy != "engine" || v.PreemptReason == "" || !v.Preemptible {
		t.Fatalf("voice state %+v", v)
	}
	if o := byName["ocr"]; o.Preemptible {
		t.Fatalf("ocr must report not preemptible: %+v", o)
	}
}

func TestConfigApplyManifestRoundTripKeepsGPUBlockAndMarkers(t *testing.T) {
	src := arbitrationManifestYAML
	var m CitadelManifest
	if err := yaml.Unmarshal([]byte(src), &m); err != nil {
		t.Fatal(err)
	}
	for i := range m.Services {
		if m.Services[i].Name == "voice" {
			m.Services[i].PreemptedBy = "engine"
			m.Services[i].PreemptReason = "why"
		}
	}
	out, err := yaml.Marshal(&m)
	if err != nil {
		t.Fatal(err)
	}
	var back CitadelManifest
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	for _, s := range back.Services {
		switch s.Name {
		case "ocr":
			if s.GPU == nil || s.GPU.Priority != 1 || s.GPU.IsPreemptible() || s.GPU.VRAMMB != 4000 {
				t.Fatalf("ocr gpu block lost: %+v", s.GPU)
			}
		case "voice":
			if s.PreemptedBy != "engine" || s.PreemptReason != "why" {
				t.Fatalf("voice markers lost: %q %q", s.PreemptedBy, s.PreemptReason)
			}
		}
	}
}

func TestAdmitGPUHeldVictimWithoutGPUBlockIsRefused(t *testing.T) {
	// A victim with no gpu block was preempted as priority 0. While its
	// preemptor runs, a restart (reconciler, boot, operator) must not put it
	// back on the GPU unchecked.
	const manifest = arbitrationManifestYAML + `  - name: plain
    type: native
    compose_file: ./services/plain.yml
    preempted_by: engine
`
	h, exec := newReservationTestHandlerWithManifest(t, manifest, oneGPU(3000, running("engine", 20000)))
	h.serviceRunningFn = func(name string) bool { return name == "engine" }
	handled, _, err := h.admitGPU(testCtx(), mustService(t, h, "plain"), 0)
	var refused *GPUAdmissionError
	if !handled || !errors.As(err, &refused) || !strings.Contains(err.Error(), "preempted for the GPU by engine") {
		t.Fatalf("want refusal while engine runs, got handled=%v err=%v", handled, err)
	}
	if len(exec.stopped) != 0 {
		t.Fatalf("stopped %v", exec.stopped)
	}

	// Once the engine is down the marker is stale: legacy path, start allowed.
	h.serviceRunningFn = func(string) bool { return false }
	handled, _, err = h.admitGPU(testCtx(), mustService(t, h, "plain"), 0)
	if handled || err != nil {
		t.Fatalf("stale marker without gpu block: handled=%v err=%v", handled, err)
	}
}

func TestAdmitGPUHeldVictimWithUnknownInventoryIsRefused(t *testing.T) {
	h, _ := arbitrationHandler(t, &status.NodeStatus{})
	if err := h.setPreemptedMarkersInManifestFile("voice", "engine", "why"); err != nil {
		t.Fatal(err)
	}
	h.serviceRunningFn = func(name string) bool { return name == "engine" }
	_, _, err := h.admitGPU(testCtx(), mustService(t, h, "voice"), 0)
	if err == nil {
		t.Fatal("a held victim must not start fail-open when the GPU inventory is unknown")
	}
}

func TestAdmitGPUMidPlanStopFailureRollsBack(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(10500, running("voice", 6000), running("image", 5000)))
	exec.failStop = map[string]bool{"image": true}
	_, preempted, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err == nil || len(preempted) != 0 {
		t.Fatalf("want error and nothing left preempted, got %v %v", preempted, err)
	}
	// Equal priority: restarted by name.
	if !reflect.DeepEqual(exec.started, []string{"image", "voice"}) {
		t.Fatalf("rollback should restart both tagged services, started %v", exec.started)
	}
	for _, name := range []string{"voice", "image"} {
		if got := mustService(t, h, name).PreemptedBy; got != "" {
			t.Fatalf("%s still tagged %q after rollback", name, got)
		}
	}
}

func TestRollbackPreemptionAfterFailedTargetStart(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	_, preempted, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err != nil || !reflect.DeepEqual(preempted, []string{"voice"}) {
		t.Fatalf("admit: %v %v", preempted, err)
	}
	// The engine's own start fails; the caller rolls back.
	if err := h.RollbackPreemption(testCtx(), "engine", preempted); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(exec.started, []string{"voice"}) || mustService(t, h, "voice").PreemptedBy != "" {
		t.Fatalf("voice not restored: started %v", exec.started)
	}
}

func TestRestoreStalePreemptionsAfterPreemptorFailedToStart(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	h.serviceRunningFn = func(name string) bool { return name == "engine" }
	if restored, err := h.RestoreStalePreemptions(testCtx()); err != nil || len(restored) != 0 {
		t.Fatalf("engine still holds the GPU: restored=%v err=%v", restored, err)
	}
	h.serviceRunningFn = func(string) bool { return false }
	restored, err := h.RestoreStalePreemptions(testCtx())
	if err != nil || !reflect.DeepEqual(restored, []string{"voice"}) || !reflect.DeepEqual(exec.started, []string{"voice"}) {
		t.Fatalf("engine is down: restored=%v started=%v err=%v", restored, exec.started, err)
	}
}

func TestStopSucceededRequiresNotRunning(t *testing.T) {
	cases := map[string]bool{
		`{"name":"e","running":false,"action":"stop"}`:                true,
		`{"name":"e","running":true,"action":"stop","message":"ext"}`: false,
		`{"name":"e","running":false,"action":"stop","error":"boom"}`: false,
		``: false,
	}
	for in, want := range cases {
		if got := stopSucceeded([]byte(in)); got != want {
			t.Errorf("stopSucceeded(%q) = %v, want %v", in, got, want)
		}
	}
}
