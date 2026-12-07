package jobs

import (
	"errors"
	"reflect"
	"strings"
	"testing"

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
	return newReservationTestHandlerWithManifest(t, arbitrationManifestYAML, st)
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
	handled, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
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
	h, exec := arbitrationHandler(t, oneGPU(9000, running("voice", 6000), running("image", 5000)))
	if _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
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
	_, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err == nil || !strings.Contains(err.Error(), "short by 12000 MB") {
		t.Fatalf("want refusal naming 12000 MB shortfall, got %v", err)
	}
	var refused *GPUAdmissionError
	if !errors.As(err, &refused) || refused.ShortfallMB != 12000 || refused.Service != "engine" {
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
	_, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err == nil || !strings.Contains(err.Error(), "ocr (not preemptible)") || !strings.Contains(err.Error(), "short by 8000 MB") {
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
	_, err := h.admitGPU(testCtx(), mustService(t, h, "voice"), 0)
	if err == nil || !strings.Contains(err.Error(), "engine (priority 10)") {
		t.Fatalf("want refusal held by engine, got %v", err)
	}
	if len(exec.stopped) != 0 {
		t.Fatalf("stopped %v", exec.stopped)
	}
}

func TestAdmitGPUWithoutGPUBlockIsNotHandled(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(0, running("voice", 6000)))
	handled, err := h.admitGPU(testCtx(), manifestService{Name: "plain"}, 8<<30)
	if handled || err != nil || len(exec.stopped) != 0 {
		t.Fatalf("no gpu block: handled=%v err=%v stopped=%v", handled, err, exec.stopped)
	}
}

func TestAdmitGPUUnknownInventoryAdmits(t *testing.T) {
	h, exec := arbitrationHandler(t, &status.NodeStatus{Services: []status.ServiceInfo{running("voice", 6000)}})
	handled, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if !handled || err != nil || len(exec.stopped) != 0 {
		t.Fatalf("no GPU reported: handled=%v err=%v stopped=%v", handled, err, exec.stopped)
	}
}

func TestAdmitGPUServiceOutsideManifestIsNeverPreempted(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(2000, running("stranger", 20000)))
	_, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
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
	if _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(exec.stopped, []string{"voice"}) {
		t.Fatalf("want only voice (on GPU 1) stopped, got %v", exec.stopped)
	}
}

func TestRestorePreemptedRestartsAfterRelease(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(9000, running("voice", 6000), running("image", 5000)))
	if _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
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
	if _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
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
	if _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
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
	if _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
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
	if _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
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
	if _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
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
