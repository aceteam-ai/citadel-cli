package jobs

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/services"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

func TestAdmitGPUCountsStartedButUnloadedService(t *testing.T) {
	// The engine is up but has not allocated its 20000 MB yet: voice must not
	// take the memory the engine is about to load into.
	engine := status.ServiceInfo{Name: "engine", Status: status.ServiceStatusRunning}
	h, exec := arbitrationHandler(t, oneGPU(22000, engine))
	_, _, err := h.admitGPU(testCtx(), mustService(t, h, "voice"), 0)
	var refused *GPUAdmissionError
	if !errors.As(err, &refused) || len(exec.stopped) != 0 {
		t.Fatalf("want voice refused while the engine's reservation is pending, got %v (stopped %v)", err, exec.stopped)
	}
}

func TestAdmitGPUVictimStillRunningAfterStopRollsBack(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	// Real stop path: voice is a host-managed native unit, which "stops" as a
	// no-op and keeps running.
	h.stopServiceFn = nil
	oldRunning, oldStop := isNativeServiceRunningFn, stopNativeServiceFn
	defer func() { isNativeServiceRunningFn, stopNativeServiceFn = oldRunning, oldStop }()
	isNativeServiceRunningFn = func(string) bool { return true }
	stopNativeServiceFn = func(string) error { return &services.ErrNativeExternallyManaged{Unit: "voice.service"} }

	_, preempted, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err == nil || !strings.Contains(err.Error(), "voice did not stop") || len(preempted) != 0 {
		t.Fatalf("want a failed preemption naming voice, got %v %v", preempted, err)
	}
	if !reflect.DeepEqual(exec.started, []string{"voice"}) || mustService(t, h, "voice").PreemptedBy != "" {
		t.Fatalf("voice must be rolled back and untagged, started %v", exec.started)
	}
}

func TestAdmitGPUWaitsForVRAMRelease(t *testing.T) {
	st := oneGPU(17000, running("voice", 6000))
	h, exec := arbitrationHandler(t, st)
	stop := h.stopServiceFn
	inner := h.collectStatus
	lag := 0
	h.stopServiceFn = func(name string) error {
		snapshot, _ := inner()
		if err := stop(name); err != nil {
			return err
		}
		// The driver reports the memory as free only after two more polls.
		lag = 2
		h.collectStatus = func() (*status.NodeStatus, error) {
			if lag > 0 {
				lag--
				return snapshot, nil
			}
			return inner()
		}
		return nil
	}
	_, preempted, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	if err != nil || !reflect.DeepEqual(preempted, []string{"voice"}) || lag != 0 {
		t.Fatalf("want admission after the release shows, got %v %v (lag %d)", preempted, err, lag)
	}
	if len(exec.started) != 0 {
		t.Fatalf("nothing should be restarted, started %v", exec.started)
	}
}

func TestAdmitGPURefusesWhenVRAMIsNeverReleased(t *testing.T) {
	st := oneGPU(17000, running("voice", 6000))
	h, exec := arbitrationHandler(t, st)
	stop := h.stopServiceFn
	snapshot, _ := h.collectStatus()
	h.stopServiceFn = func(name string) error {
		if err := stop(name); err != nil {
			return err
		}
		h.collectStatus = func() (*status.NodeStatus, error) { return snapshot, nil }
		return nil
	}
	_, preempted, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
	var refused *GPUAdmissionError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "not released") || len(preempted) != 0 {
		t.Fatalf("want a refusal after the release wait, got %v %v", preempted, err)
	}
	if !reflect.DeepEqual(exec.started, []string{"voice"}) {
		t.Fatalf("voice must be rolled back, started %v", exec.started)
	}
}

func TestGPUStartAbortRollsBackAndBacksOff(t *testing.T) {
	st := oneGPU(17000, running("voice", 6000))
	h, exec := arbitrationHandler(t, st)
	h.serviceRunningFn = func(string) bool { return false } // the engine never came up
	tx, err := h.beginGPUStart(testCtx(), mustService(t, h, "engine"), 0)
	if err != nil || tx == nil || !reflect.DeepEqual(tx.adm.preempted, []string{"voice"}) {
		t.Fatalf("begin: %+v %v", tx, err)
	}
	tx.abort()
	tx.abort() // idempotent
	if !reflect.DeepEqual(exec.started, []string{"voice"}) || mustService(t, h, "voice").PreemptedBy != "" {
		t.Fatalf("abort must restore voice once, started %v", exec.started)
	}

	// voice is back on the card; the next start that would preempt it waits.
	*st = *oneGPU(17000, running("voice", 6000))
	exec.stopped = nil
	_, err = h.beginGPUStart(testCtx(), mustService(t, h, "engine"), 0)
	var refused *GPUAdmissionError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "will not preempt voice again") || len(exec.stopped) != 0 {
		t.Fatalf("want backoff refusal before any stop, got %v (stopped %v)", err, exec.stopped)
	}

	// After the backoff the start may preempt again; a success clears it.
	h.gpuSleepFn(gpuBackoffBase + time.Second)
	tx, err = h.beginGPUStart(testCtx(), mustService(t, h, "engine"), 0)
	if err != nil || tx == nil {
		t.Fatalf("after backoff: %v", err)
	}
	h.serviceRunningFn = func(string) bool { return true }
	st.Services = append(st.Services, running("engine", 19000))
	if err := (&GPUStart{tx: tx}).Finish(nil); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if until := h.gpuBackoffUntil("engine"); !until.IsZero() {
		t.Fatalf("a successful start must clear the backoff, still until %v", until)
	}
}

func TestGPUBackoffDoublesAndCaps(t *testing.T) {
	h, _ := arbitrationHandler(t, oneGPU(17000))
	start := h.gpuNow()
	var got []time.Duration
	for i := 0; i < 8; i++ {
		got = append(got, h.recordGPUBackoff("engine").Sub(start))
	}
	want := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("backoff = %v, want %v", got, want)
	}
}

func TestGPUStartConfirm(t *testing.T) {
	logs := func() (JobContext, *[]string) {
		var mu sync.Mutex
		var lines []string
		return JobContext{LogFn: func(_ string, msg string) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, msg)
		}}, &lines
	}

	t.Run("exits while loading", func(t *testing.T) {
		h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
		// Seen running once, then gone.
		calls := 0
		h.serviceRunningFn = func(string) bool { calls++; return calls == 1 }
		tx, err := h.beginGPUStart(testCtx(), mustService(t, h, "engine"), 0)
		if err != nil || tx == nil {
			t.Fatal(err)
		}
		err = (&GPUStart{tx: tx}).Finish(nil)
		if err == nil || !strings.Contains(err.Error(), "exited within") {
			t.Fatalf("want an early-exit failure, got %v", err)
		}
		if !reflect.DeepEqual(exec.started, []string{"voice"}) {
			t.Fatalf("a failed placement check must restore voice, started %v", exec.started)
		}
	})

	t.Run("running without VRAM warns", func(t *testing.T) {
		h, _ := arbitrationHandler(t, oneGPU(23000))
		h.serviceRunningFn = func(string) bool { return true }
		ctx, lines := logs()
		tx, err := h.beginGPUStart(ctx, mustService(t, h, "engine"), 0)
		if err != nil || tx == nil {
			t.Fatal(err)
		}
		if err := (&GPUStart{tx: tx}).Finish(nil); err != nil {
			t.Fatalf("a lazily loading engine must not fail: %v", err)
		}
		if !strings.Contains(strings.Join(*lines, "\n"), "holds no VRAM on GPU 0") {
			t.Fatalf("want a loud CPU warning, got %v", *lines)
		}
	})

	t.Run("on the reserved GPU", func(t *testing.T) {
		st := oneGPU(23000)
		h, _ := arbitrationHandler(t, st)
		h.serviceRunningFn = func(string) bool { return true }
		ctx, lines := logs()
		tx, err := h.beginGPUStart(ctx, mustService(t, h, "engine"), 0)
		if err != nil || tx == nil {
			t.Fatal(err)
		}
		st.Services = []status.ServiceInfo{running("engine", 19000)}
		if err := (&GPUStart{tx: tx}).Finish(nil); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(*lines, "\n"), "engine holds 19000 MB on GPU 0") {
			t.Fatalf("want a placement confirmation, got %v", *lines)
		}
	})
}

func TestRollbackPreemptionHighestPriorityFirstAndKeepsOperatorStop(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000))
	for _, name := range []string{"voice", "image", "ocr"} {
		if err := h.setPreemptedMarkersInManifestFile(name, "engine", "test"); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.setDesiredStatusInManifestFile("image", "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := h.RollbackPreemption(testCtx(), "engine", []string{"voice", "image", "ocr"}); err != nil {
		t.Fatal(err)
	}
	// ocr (priority 1) before voice (priority 0); image was operator-stopped.
	if !reflect.DeepEqual(exec.started, []string{"ocr", "voice"}) {
		t.Fatalf("started %v, want [ocr voice]", exec.started)
	}
	image := mustService(t, h, "image")
	if image.PreemptedBy != "" || image.DesiredStatus != "stopped" {
		t.Fatalf("image: marker %q, desired_status %q", image.PreemptedBy, image.DesiredStatus)
	}
}

func TestGPUTransitionLockSerializesAndReenters(t *testing.T) {
	h, _ := arbitrationHandler(t, oneGPU(17000))
	held, release, err := h.acquireGPUTransition(testCtx())
	if err != nil || !gpuTransitionHeld(held) {
		t.Fatalf("acquire: %v", err)
	}
	// A rollback start inside the transition must not wait on its own lock.
	if _, inner, err := h.acquireGPUTransition(held); err != nil {
		t.Fatalf("re-entry: %v", err)
	} else {
		inner()
	}
	got := make(chan struct{})
	go func() {
		_, r, err := h.acquireGPUTransition(JobContext{Ctx: context.Background()})
		if err == nil {
			r()
		}
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("a second transition acquired the lock while it was held")
	case <-time.After(300 * time.Millisecond):
	}
	release()
	select {
	case <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the second transition never acquired the released lock")
	}
}

func TestAdmitGPUCountsUnloadedEngineByItsEstimate(t *testing.T) {
	est := status.EngineVRAMEstimateMB("vllm")
	if est <= 0 {
		t.Skip("no vllm VRAM estimate in this build")
	}
	// vllm declares a gpu block without vram_mb: admission sizes it by the
	// engine estimate, and so must the reservation it holds while loading.
	manifest := `node:
  name: test-node
services:
  - name: vllm
    type: native
    gpu:
      priority: 10
  - name: voice
    type: native
    gpu:
      vram_mb: 6000
`
	free := est + 6000 // enough for voice only if vllm's pending load is ignored
	// vllm is native, so it has no measurable footprint: the only used
	// memory is driver overhead, which shows it has not loaded.
	st := &status.NodeStatus{
		GPU:      []status.GPUMetrics{{Index: 0, MemoryTotalMB: free + 300, MemoryFreeMB: free}},
		Services: []status.ServiceInfo{{Name: "vllm", Status: status.ServiceStatusRunning}},
	}
	h, exec := newReservationTestHandlerWithManifest(t, manifest, st)
	installFakeGPUNode(h, exec, st)
	_, _, err := h.admitGPU(testCtx(), mustService(t, h, "voice"), 0)
	var refused *GPUAdmissionError
	if !errors.As(err, &refused) || len(exec.stopped) != 0 {
		t.Fatalf("want voice refused while vllm's estimated load is pending, got %v (stopped %v)", err, exec.stopped)
	}
}

func TestGPUStartConfirmNeverSeenRunningOnlyWarns(t *testing.T) {
	// The running probe cannot see this service (a container outside the
	// citadel-<name> convention, or a native engine still loading). That is
	// not evidence of a crash: the start stands and nothing is rolled back.
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	h.serviceRunningFn = func(string) bool { return false }
	var lines []string
	ctx := JobContext{LogFn: func(_ string, msg string) { lines = append(lines, msg) }}
	tx, err := h.beginGPUStart(ctx, mustService(t, h, "engine"), 0)
	if err != nil || tx == nil {
		t.Fatal(err)
	}
	if err := (&GPUStart{tx: tx}).Finish(nil); err != nil {
		t.Fatalf("an unobservable start must not fail: %v", err)
	}
	if len(exec.started) != 0 {
		t.Fatalf("nothing may be rolled back, started %v", exec.started)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "could not confirm engine is running") {
		t.Fatalf("want a warning, got %v", lines)
	}
}

func TestServiceStartJobCommitsOrRollsBackGPUTransition(t *testing.T) {
	startJob := &nexus.Job{ID: "j-start", Type: "SERVICE_START", Payload: map[string]string{"service": "engine"}}

	t.Run("commit", func(t *testing.T) {
		h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
		h.nativeServiceServingFn = func(string) bool { return false }
		h.nativeServiceStartFn = func(string, string) (*services.NativeProcess, error) { return &services.NativeProcess{}, nil }
		h.serviceRunningFn = func(name string) bool { return name == "engine" }
		out, err := h.Execute(testCtx(), startJob)
		if err != nil || !strings.Contains(string(out), `"running":true`) {
			t.Fatalf("SERVICE_START = %s, %v", out, err)
		}
		if !reflect.DeepEqual(exec.stopped, []string{"voice"}) || len(exec.started) != 0 {
			t.Fatalf("stopped %v started %v, want voice preempted and kept down", exec.stopped, exec.started)
		}
		if mustService(t, h, "voice").PreemptedBy != "engine" {
			t.Fatal("voice must stay tagged while the engine runs")
		}
	})

	t.Run("abort", func(t *testing.T) {
		h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
		h.nativeServiceServingFn = func(string) bool { return false }
		h.nativeServiceStartFn = func(string, string) (*services.NativeProcess, error) { return nil, errors.New("boom") }
		h.serviceRunningFn = func(string) bool { return false }
		out, _ := h.Execute(testCtx(), startJob)
		if !strings.Contains(string(out), "boom") {
			t.Fatalf("want the start failure reported, got %s", out)
		}
		if !reflect.DeepEqual(exec.started, []string{"voice"}) || mustService(t, h, "voice").PreemptedBy != "" {
			t.Fatalf("a failed start must restore voice, started %v", exec.started)
		}
		if h.gpuBackoffUntil("engine").IsZero() {
			t.Fatal("a failed preempting start must enter backoff")
		}
	})
}

func TestRestorePreemptedRetriesRefusalAndBusyLock(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	if _, _, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0); err != nil {
		t.Fatal(err)
	}
	failures := []error{
		&GPUAdmissionError{Service: "voice", Reason: "memory not free yet"},
		errors.New("local service start voice: fine-tune reservation operation already in progress: busy"),
	}
	h.startServiceFn = func(name string) error {
		if len(failures) > 0 {
			err := failures[0]
			failures = failures[1:]
			return err
		}
		return exec.start(name)
	}
	restored, err := h.RestorePreempted(testCtx(), "engine")
	if err != nil || !reflect.DeepEqual(restored, []string{"voice"}) {
		t.Fatalf("restore after transient failures: %v %v", restored, err)
	}
}

// unmeasuredManifest declares two native GPU services (no footprint is ever
// measured for them) and one container service.
func unmeasuredManifest() *serviceManifest {
	return &serviceManifest{Services: []manifestService{
		{Name: "native-a", Type: "native", GPU: &status.GPURequirement{VRAMMB: 12000, Priority: 0}},
		{Name: "native-b", Type: "native", GPU: &status.GPURequirement{VRAMMB: 6000, Priority: 0}},
		{Name: "container", GPU: &status.GPURequirement{VRAMMB: 5000, Priority: 0}},
	}}
}

func nativeRunning(name string) status.ServiceInfo {
	return status.ServiceInfo{Name: name, Status: status.ServiceStatusRunning}
}

func inventoryOf(st *status.NodeStatus) []status.GPUInventory { return gpuInventoryFrom(st.GPU) }

// effectiveFreeMB is the planner's free memory on gpu: reported free minus
// every holder's unallocated reservation there.
func effectiveFreeMB(inv []status.GPUInventory, holders []status.GPUHolder, gpu int) int {
	free := 0
	for _, g := range inv {
		if g.Index == gpu {
			free = g.FreeMB
		}
	}
	for _, h := range holders {
		if h.GPU == gpu && h.ReservedMB > h.VRAMMB {
			free -= h.ReservedMB - max(h.VRAMMB, 0)
		}
	}
	return free
}

func TestGPUHoldersLoadedNativeIsNotCountedTwice(t *testing.T) {
	// native-a has loaded its 12000 MB (plus 300 MB driver overhead on the
	// card): its declaration is already out of the free memory.
	st := &status.NodeStatus{
		GPU:      []status.GPUMetrics{{Index: 0, MemoryTotalMB: 24576, MemoryFreeMB: 24576 - 12300}},
		Services: []status.ServiceInfo{nativeRunning("native-a")},
	}
	inv := inventoryOf(st)
	holders := gpuHoldersFrom(st, "", unmeasuredManifest(), inv)
	if got := effectiveFreeMB(inv, holders, 0); got != inv[0].FreeMB {
		t.Fatalf("effective free = %d, want the reported %d (holders %+v)", got, inv[0].FreeMB, holders)
	}
	plan := status.PlanGPUAdmission(inv, holders, status.GPUAdmissionRequest{Name: "ocr", VRAMMB: 10000, Priority: 0})
	if !plan.Fits || len(plan.Preempt) != 0 {
		t.Fatalf("a co-resident start that fits must be admitted without preemption: %+v", plan)
	}
}

func TestGPUHoldersLoadedNativeLeavesIdleCardFree(t *testing.T) {
	// Two cards; native-a has loaded on card 0 (placement unknown to us).
	st := &status.NodeStatus{
		GPU: []status.GPUMetrics{
			{Index: 0, MemoryTotalMB: 24576, MemoryFreeMB: 24576 - 12300},
			{Index: 1, MemoryTotalMB: 24576, MemoryFreeMB: 24576 - 300},
		},
		Services: []status.ServiceInfo{nativeRunning("native-a")},
	}
	inv := inventoryOf(st)
	holders := gpuHoldersFrom(st, "", unmeasuredManifest(), inv)
	if got := effectiveFreeMB(inv, holders, 1); got != inv[1].FreeMB {
		t.Fatalf("idle card 1 charged: effective free %d, reported %d (holders %+v)", got, inv[1].FreeMB, holders)
	}
	plan := status.PlanGPUAdmission(inv, holders, status.GPUAdmissionRequest{Name: "engine", VRAMMB: 20000, Priority: 10})
	if !plan.Fits || plan.GPU != 1 || len(plan.Preempt) != 0 {
		t.Fatalf("want engine on idle GPU 1 without preemption: %+v", plan)
	}
}

func TestGPUHoldersUnloadedNativeStaysReserved(t *testing.T) {
	// native-a is serving but has not loaded yet: only driver overhead used.
	st := &status.NodeStatus{
		GPU:      []status.GPUMetrics{{Index: 0, MemoryTotalMB: 24576, MemoryFreeMB: 24276}},
		Services: []status.ServiceInfo{nativeRunning("native-a")},
	}
	inv := inventoryOf(st)
	holders := gpuHoldersFrom(st, "", unmeasuredManifest(), inv)
	if got, want := effectiveFreeMB(inv, holders, 0), 24276-(12000-300); got != want {
		t.Fatalf("effective free = %d, want %d (holders %+v)", got, want, holders)
	}
}

func TestGPUHoldersNativeVictimCreditMatchesItsRelease(t *testing.T) {
	// Conservation: stopping native-a must free exactly what the planner
	// credits for it, whether it is loaded or not.
	for _, loaded := range []int{12000, 4000, 0} {
		before := &status.NodeStatus{
			GPU:      []status.GPUMetrics{{Index: 0, MemoryTotalMB: 24576, MemoryFreeMB: 24576 - 300 - loaded}},
			Services: []status.ServiceInfo{nativeRunning("native-a")},
		}
		after := &status.NodeStatus{
			GPU: []status.GPUMetrics{{Index: 0, MemoryTotalMB: 24576, MemoryFreeMB: 24576 - 300}},
		}
		m := unmeasuredManifest()
		inv := inventoryOf(before)
		holders := gpuHoldersFrom(before, "", m, inv)
		credit := 0
		for _, h := range holders {
			if h.Name == "native-a" {
				if !h.Preemptible {
					t.Fatalf("single-GPU native-a must be preemptible: %+v", h)
				}
				credit += max(h.ReservedMB, h.VRAMMB)
			}
		}
		invAfter := inventoryOf(after)
		got := effectiveFreeMB(inv, holders, 0) + credit
		want := effectiveFreeMB(invAfter, gpuHoldersFrom(after, "", m, invAfter), 0)
		// The 300 MB of driver overhead is credited to the native too (it
		// cannot be told apart), so the credit may exceed the release by at
		// most that much, and only while the native has not fully loaded.
		if over := got - want; over < 0 || over > 300 || (loaded == 12000 && over != 0) {
			t.Fatalf("loaded %d: effective free + credit = %d, after stop = %d", loaded, got, want)
		}
	}
}

func TestGPUHoldersUnmeasuredNeverShareMemory(t *testing.T) {
	// 8000 MB on the card is unaccounted for; native-a (12000) and native-b
	// (6000) may claim at most that much between them.
	st := &status.NodeStatus{
		GPU:      []status.GPUMetrics{{Index: 0, MemoryTotalMB: 24576, MemoryFreeMB: 24576 - 8000}},
		Services: []status.ServiceInfo{nativeRunning("native-a"), nativeRunning("native-b")},
	}
	inv := inventoryOf(st)
	holders := gpuHoldersFrom(st, "", unmeasuredManifest(), inv)
	claimed, pending := 0, 0
	for _, h := range holders {
		claimed += h.VRAMMB
		pending += h.ReservedMB - h.VRAMMB
	}
	if claimed != 8000 || pending != 18000-8000 {
		t.Fatalf("claimed %d pending %d, want 8000 and 10000 (holders %+v)", claimed, pending, holders)
	}
}

func TestGPUHoldersMeasuredTenantIsNotCreditedToNative(t *testing.T) {
	// The container holds 5000 MB (measured); native-a has not loaded. The
	// container's memory must not count as native-a's.
	container := running("container", 5000)
	st := &status.NodeStatus{
		GPU:      []status.GPUMetrics{{Index: 0, MemoryTotalMB: 24576, MemoryFreeMB: 24576 - 5300}},
		Services: []status.ServiceInfo{container, nativeRunning("native-a")},
	}
	inv := inventoryOf(st)
	for _, h := range gpuHoldersFrom(st, "", unmeasuredManifest(), inv) {
		if h.Name == "native-a" && (h.VRAMMB != 300 || h.ReservedMB != 12000) {
			t.Fatalf("native-a = %+v, want only the 300 MB unattributed credited", h)
		}
	}
}

func TestAddServingNativesReportsUncollectedNatives(t *testing.T) {
	st := &status.NodeStatus{Services: []status.ServiceInfo{
		{Name: "native-b", Status: status.ServiceStatusError},
		{Name: "container", Status: status.ServiceStatusRunning},
	}}
	natives := []manifestService{{Name: "native-a", Type: "native"}, {Name: "native-b", Type: "native"}, {Name: "native-c", Type: "native"}}
	serving := map[string]bool{"native-a": true, "native-b": true}
	addServingNatives(st, natives, func(name string) bool { return serving[name] })
	got := map[string]string{}
	for _, s := range st.Services {
		got[s.Name] = s.Status
	}
	want := map[string]string{
		"native-a":  status.ServiceStatusRunning,
		"native-b":  status.ServiceStatusRunning,
		"container": status.ServiceStatusRunning,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("services = %v, want %v", got, want)
	}
}

func TestGPUStartCrashStopsTargetBeforeRollback(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	// Seen running, then gone twice (a crash), then back up: the restart
	// policy brought the container back before abort looked.
	calls := 0
	h.serviceRunningFn = func(string) bool {
		calls++
		return calls == 1 || calls > 3
	}
	tx, err := h.beginGPUStart(testCtx(), mustService(t, h, "engine"), 0)
	if err != nil || tx == nil {
		t.Fatal(err)
	}
	var order []string
	stop := h.stopServiceFn
	h.stopServiceFn = func(name string) error {
		order = append(order, "stop "+name)
		if name == "engine" {
			h.serviceRunningFn = func(string) bool { return false }
		}
		return stop(name)
	}
	err = (&GPUStart{tx: tx}).Finish(nil)
	if err == nil || !strings.Contains(err.Error(), "exited within") {
		t.Fatalf("want an early-exit failure, got %v", err)
	}
	if !reflect.DeepEqual(order, []string{"stop engine"}) || !reflect.DeepEqual(exec.started, []string{"voice"}) {
		t.Fatalf("want engine stopped then voice restored, stops %v started %v", order, exec.started)
	}
	if h.gpuBackoffUntil("engine").IsZero() {
		t.Fatal("a crashed preempting start must enter backoff")
	}
}

func TestGPUStartCrashKeepsVictimsDownWhenTargetWillNotStop(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	calls := 0
	h.serviceRunningFn = func(string) bool { calls++; return calls == 1 }
	tx, err := h.beginGPUStart(testCtx(), mustService(t, h, "engine"), 0)
	if err != nil || tx == nil {
		t.Fatal(err)
	}
	exec.failStop = map[string]bool{"engine": true}
	if err := (&GPUStart{tx: tx}).Finish(nil); err == nil {
		t.Fatal("want the early-exit failure")
	}
	if len(exec.started) != 0 || mustService(t, h, "voice").PreemptedBy != "engine" {
		t.Fatalf("voice must stay down and tagged while engine cannot be stopped, started %v", exec.started)
	}
	if h.gpuBackoffUntil("engine").IsZero() {
		t.Fatal("the failed start must still enter backoff")
	}
}

func TestGPUStartConfirmCancelledIsNotACrash(t *testing.T) {
	h, exec := arbitrationHandler(t, oneGPU(17000, running("voice", 6000)))
	h.serviceRunningFn = func(string) bool { t.Fatal("a cancelled check must not probe"); return false }
	cctx, cancel := context.WithCancel(context.Background())
	var lines []string
	ctx := JobContext{Ctx: cctx, LogFn: func(_ string, msg string) { lines = append(lines, msg) }}
	tx, err := h.beginGPUStart(ctx, mustService(t, h, "engine"), 0)
	if err != nil || tx == nil {
		t.Fatal(err)
	}
	cancel()
	start := h.gpuNow()
	if err := (&GPUStart{tx: tx}).Finish(nil); err != nil {
		t.Fatalf("a cancelled placement check must not fail the start: %v", err)
	}
	if waited := h.gpuNow().Sub(start); waited != 0 {
		t.Fatalf("a cancelled check must return at once, waited %v", waited)
	}
	if len(exec.started) != 0 || !strings.Contains(strings.Join(lines, "\n"), "cancelled") {
		t.Fatalf("want no rollback and a warning, started %v lines %v", exec.started, lines)
	}
}

func TestRestorePreemptedActsOnCurrentManifest(t *testing.T) {
	cases := []struct {
		name        string
		mutate      func(h *ServiceHandler) error
		wantStarted []string
		wantVoiceBy string
	}{
		{
			name:        "operator stopped voice during the restore",
			mutate:      func(h *ServiceHandler) error { return h.setDesiredStatusInManifestFile("voice", "stopped") },
			wantStarted: []string{"image"},
		},
		{
			name:        "another service preempted voice during the restore",
			mutate:      func(h *ServiceHandler) error { return h.setPreemptedMarkersInManifestFile("voice", "ocr", "test") },
			wantStarted: []string{"image"},
			wantVoiceBy: "ocr",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, exec := arbitrationHandler(t, oneGPU(12000, running("voice", 6000), running("image", 5000)))
			_, preempted, err := h.admitGPU(testCtx(), mustService(t, h, "engine"), 0)
			if err != nil || len(preempted) != 2 {
				t.Fatalf("engine must preempt voice and image: %v %v", preempted, err)
			}
			h.startServiceFn = func(name string) error {
				if name == "image" {
					if err := tc.mutate(h); err != nil {
						return err
					}
				}
				return exec.start(name)
			}
			restored, err := h.RestorePreempted(testCtx(), "engine")
			if err != nil || !reflect.DeepEqual(restored, tc.wantStarted) || !reflect.DeepEqual(exec.started, tc.wantStarted) {
				t.Fatalf("restored %v started %v err %v, want %v", restored, exec.started, err, tc.wantStarted)
			}
			if got := mustService(t, h, "voice").PreemptedBy; got != tc.wantVoiceBy {
				t.Fatalf("voice preempted_by = %q, want %q", got, tc.wantVoiceBy)
			}
		})
	}
}
