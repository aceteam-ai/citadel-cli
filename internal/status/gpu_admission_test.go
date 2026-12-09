package status

import (
	"context"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// oneGPU24 is a fake single 24 GB card with the given free MB.
func oneGPU24(freeMB int) []GPUInventory {
	return []GPUInventory{{Index: 0, TotalMB: 24576, FreeMB: freeMB}}
}

func TestPlanGPUAdmission_FitsWithoutPreemption(t *testing.T) {
	plan := PlanGPUAdmission(oneGPU24(20000), []GPUHolder{
		{Name: "voice", GPU: 0, VRAMMB: 4000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 18000, Priority: 10})
	if !plan.Fits || len(plan.Preempt) != 0 || plan.GPU != 0 {
		t.Fatalf("want fit on GPU 0 with no preemption, got %+v", plan)
	}
}

func TestPlanGPUAdmission_PreemptOne(t *testing.T) {
	// The acceptance case: engine at priority 10 needs 20 GB on a 24 GB card
	// where a priority-0 voice service holds 6 GB.
	plan := PlanGPUAdmission(oneGPU24(17000), []GPUHolder{
		{Name: "voice", GPU: 0, VRAMMB: 6000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 20000, Priority: 10})
	if !plan.Fits {
		t.Fatalf("want fit after preempting voice, got %+v", plan)
	}
	if !reflect.DeepEqual(plan.Preempt, []string{"voice"}) {
		t.Fatalf("Preempt = %v, want [voice]", plan.Preempt)
	}
	if !strings.Contains(plan.Reason, "engine") || !strings.Contains(plan.Reason, "priority 10") {
		t.Fatalf("reason should name the preemptor and its priority: %q", plan.Reason)
	}
}

func TestPlanGPUAdmission_PreemptSeveralLowestPriorityFirst(t *testing.T) {
	// 2000 free, need 14000: must free 12000. Lowest priority goes first, so
	// ocr (priority 1) is only taken after both priority-0 services.
	plan := PlanGPUAdmission(oneGPU24(2000), []GPUHolder{
		{Name: "ocr", GPU: 0, VRAMMB: 8000, Priority: 1, Preemptible: true},
		{Name: "voice", GPU: 0, VRAMMB: 6000, Priority: 0, Preemptible: true},
		{Name: "image", GPU: 0, VRAMMB: 5000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 14000, Priority: 10})
	if !plan.Fits {
		t.Fatalf("want fit, got %+v", plan)
	}
	want := []string{"voice", "image", "ocr"}
	if !reflect.DeepEqual(plan.Preempt, want) {
		t.Fatalf("Preempt = %v, want %v", plan.Preempt, want)
	}
}

func TestPlanGPUAdmission_StopsAtMinimalPrefix(t *testing.T) {
	plan := PlanGPUAdmission(oneGPU24(2000), []GPUHolder{
		{Name: "voice", GPU: 0, VRAMMB: 6000, Priority: 0, Preemptible: true},
		{Name: "image", GPU: 0, VRAMMB: 5000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 7000, Priority: 10})
	if !plan.Fits || !reflect.DeepEqual(plan.Preempt, []string{"voice"}) {
		t.Fatalf("want only voice preempted, got %+v", plan)
	}
}

func TestPlanGPUAdmission_RefuseNamesShortfallMB(t *testing.T) {
	plan := PlanGPUAdmission(oneGPU24(2000), []GPUHolder{
		{Name: "voice", GPU: 0, VRAMMB: 6000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 30000, Priority: 10})
	if plan.Fits {
		t.Fatalf("30000 MB cannot fit a 24 GB card, got %+v", plan)
	}
	if plan.ShortfallMB != 22000 {
		t.Fatalf("ShortfallMB = %d, want 22000 (30000 - 2000 free - 6000 reclaimable)", plan.ShortfallMB)
	}
	if !strings.Contains(plan.Reason, "short by 22000 MB") {
		t.Fatalf("reason must name the shortfall in MB: %q", plan.Reason)
	}
	if len(plan.Preempt) != 0 {
		t.Fatalf("a refusal must not preempt anything, got %v", plan.Preempt)
	}
}

func TestPlanGPUAdmission_NonPreemptibleBlocks(t *testing.T) {
	plan := PlanGPUAdmission(oneGPU24(2000), []GPUHolder{
		{Name: "ocr", GPU: 0, VRAMMB: 12000, Priority: 0, Preemptible: false},
		{Name: "voice", GPU: 0, VRAMMB: 4000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 14000, Priority: 10})
	if plan.Fits {
		t.Fatalf("non-preemptible ocr must block, got %+v", plan)
	}
	if plan.ShortfallMB != 8000 {
		t.Fatalf("ShortfallMB = %d, want 8000", plan.ShortfallMB)
	}
	if !reflect.DeepEqual(plan.Blocked, []string{"ocr"}) {
		t.Fatalf("Blocked = %v, want [ocr]", plan.Blocked)
	}
	if !strings.Contains(plan.Reason, "ocr (not preemptible)") {
		t.Fatalf("reason must name the blocking holder: %q", plan.Reason)
	}
}

func TestPlanGPUAdmission_EqualOrHigherPriorityBlocks(t *testing.T) {
	// A low-priority start never preempts a higher- or equal-priority holder:
	// this is what keeps a preempted voice service from evicting the engine
	// when an operator or the reconciler tries to start it again.
	for _, holderPriority := range []int{0, 10} {
		plan := PlanGPUAdmission(oneGPU24(4000), []GPUHolder{
			{Name: "engine", GPU: 0, VRAMMB: 20000, Priority: holderPriority, Preemptible: true},
		}, GPUAdmissionRequest{Name: "voice", VRAMMB: 6000, Priority: 0})
		if plan.Fits || len(plan.Preempt) != 0 {
			t.Fatalf("holder priority %d: voice must be refused, got %+v", holderPriority, plan)
		}
		if plan.ShortfallMB != 2000 {
			t.Fatalf("holder priority %d: ShortfallMB = %d, want 2000", holderPriority, plan.ShortfallMB)
		}
	}
}

func TestPlanGPUAdmission_PicksGPUNeedingFewestPreemptions(t *testing.T) {
	gpus := []GPUInventory{
		{Index: 0, TotalMB: 24576, FreeMB: 2000},
		{Index: 1, TotalMB: 24576, FreeMB: 9000},
	}
	plan := PlanGPUAdmission(gpus, []GPUHolder{
		{Name: "voice", GPU: 0, VRAMMB: 20000, Priority: 0, Preemptible: true},
		{Name: "image", GPU: 1, VRAMMB: 6000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 8000, Priority: 10})
	if !plan.Fits || plan.GPU != 1 || len(plan.Preempt) != 0 {
		t.Fatalf("want GPU 1 with no preemption, got %+v", plan)
	}

	// Both GPUs need one stop; the one that frees less VRAM (disrupts less) wins.
	plan = PlanGPUAdmission(gpus, []GPUHolder{
		{Name: "voice", GPU: 0, VRAMMB: 20000, Priority: 0, Preemptible: true},
		{Name: "image", GPU: 1, VRAMMB: 6000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 15000, Priority: 10})
	if !plan.Fits || plan.GPU != 1 || !reflect.DeepEqual(plan.Preempt, []string{"image"}) {
		t.Fatalf("want GPU 1 preempting image (one stop), got %+v", plan)
	}
}

func TestPlanGPUAdmission_NoRequirementIsNoOp(t *testing.T) {
	plan := PlanGPUAdmission(oneGPU24(0), []GPUHolder{
		{Name: "voice", GPU: 0, VRAMMB: 6000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 0, Priority: 10})
	if !plan.Fits || len(plan.Preempt) != 0 {
		t.Fatalf("unknown requirement must never preempt, got %+v", plan)
	}
}

func TestGPURequirementYAML(t *testing.T) {
	var spec struct {
		GPU *GPURequirement `yaml:"gpu"`
	}
	if err := yaml.Unmarshal([]byte("gpu:\n  vram_mb: 20000\n  priority: 10\n  preemptible: false\n"), &spec); err != nil {
		t.Fatal(err)
	}
	if spec.GPU == nil || spec.GPU.VRAMMB != 20000 || spec.GPU.Priority != 10 || spec.GPU.IsPreemptible() {
		t.Fatalf("parsed %+v", spec.GPU)
	}

	spec.GPU = nil
	if err := yaml.Unmarshal([]byte("gpu: {}\n"), &spec); err != nil {
		t.Fatal(err)
	}
	if spec.GPU == nil || spec.GPU.Priority != 0 || !spec.GPU.IsPreemptible() || spec.GPU.VRAMMB != 0 {
		t.Fatalf("defaults: want priority 0, preemptible, vram from estimate; got %+v", spec.GPU)
	}

	var nilSpec *GPURequirement
	if !nilSpec.IsPreemptible() || nilSpec.PriorityOrDefault() != 0 {
		t.Fatal("an undeclared gpu block must behave as priority 0, preemptible")
	}

	if err := (&GPURequirement{VRAMMB: -1}).Validate(); err == nil {
		t.Fatal("negative vram_mb must be rejected")
	}
}

func TestParseComputeAppsByGPU(t *testing.T) {
	gpus := "35, 0, GPU-aaa\n0, 1, GPU-bbb\n"
	if got := parseGPUUtil(gpus); got != 35 {
		t.Fatalf("parseGPUUtil with index/uuid columns = %v, want 35", got)
	}
	index := parseGPUIndexByUUID(gpus)
	if !reflect.DeepEqual(index, map[string]int{"GPU-aaa": 0, "GPU-bbb": 1}) {
		t.Fatalf("index map = %v", index)
	}
	apps := "100, 6000, GPU-aaa\n200, 1000, GPU-aaa\n200, 3000, GPU-bbb\n300, 50, GPU-unknown\n"
	byGPU := parseComputeAppsByGPU(apps, index)
	want := map[int]map[int]int{100: {0: 6000}, 200: {0: 1000, 1: 3000}}
	if !reflect.DeepEqual(byGPU, want) {
		t.Fatalf("byGPU = %v, want %v", byGPU, want)
	}
	// The pid -> total parser ignores the extra column.
	if total := parseComputeApps(apps); total[200] != 4000*(1<<20) {
		t.Fatalf("parseComputeApps total for pid 200 = %d", total[200])
	}
	got := attributeVRAMByGPU(byGPU, map[int]struct{}{200: {}})
	if !reflect.DeepEqual(got, map[int]int{0: 1000, 1: 3000}) {
		t.Fatalf("attributeVRAMByGPU = %v", got)
	}
	if attributeVRAMByGPU(byGPU, map[int]struct{}{999: {}}) != nil {
		t.Fatal("no matching pid must yield nil")
	}
	// A driver without gpu_uuid yields no placement, never a wrong one.
	if len(parseComputeAppsByGPU("100, 6000\n", index)) != 0 {
		t.Fatal("two-column rows must not be placed")
	}
}

func TestPlanGPUAdmission_KeepsHeadroomFree(t *testing.T) {
	gpus := []GPUInventory{{Index: 0, TotalMB: 24576, FreeMB: 20000, HeadroomMB: GPUAdmissionHeadroomMB(24576)}}
	plan := PlanGPUAdmission(gpus, nil, GPUAdmissionRequest{Name: "engine", VRAMMB: 19800, Priority: 10})
	if plan.Fits || plan.ShortfallMB != 1028 {
		t.Fatalf("19800 MB + 1228 MB headroom must not fit in 20000 MB free, got %+v", plan)
	}
	if !strings.Contains(plan.Reason, "1228 MB headroom") {
		t.Fatalf("reason must name the headroom: %q", plan.Reason)
	}
	if got := GPUAdmissionHeadroomMB(4096); got != 512 {
		t.Fatalf("small card headroom = %d, want 512", got)
	}
	if got := GPUAdmissionHeadroomMB(81920); got != 2048 {
		t.Fatalf("large card headroom = %d, want 2048", got)
	}
}

func TestPlanGPUAdmission_ChargesUnallocatedReservation(t *testing.T) {
	// The engine started but has loaded only 1000 of its declared 20000 MB:
	// the 19000 MB it will still allocate is not free for voice.
	plan := PlanGPUAdmission(oneGPU24(22000), []GPUHolder{
		{Name: "engine", GPU: 0, VRAMMB: 1000, ReservedMB: 20000, Priority: 10, Preemptible: true},
	}, GPUAdmissionRequest{Name: "voice", VRAMMB: 6000, Priority: 0})
	if plan.Fits || plan.ShortfallMB != 3000 {
		t.Fatalf("want refusal short by 3000 MB (22000 free - 19000 pending), got %+v", plan)
	}
}

func TestPlanGPUAdmission_VictimCreditIsItsReservation(t *testing.T) {
	// voice holds 1000 MB now but reserves 6000: 10000 free - 5000 pending
	// leaves 5000, and stopping voice gives back the full 6000.
	plan := PlanGPUAdmission(oneGPU24(10000), []GPUHolder{
		{Name: "voice", GPU: 0, VRAMMB: 1000, ReservedMB: 6000, Priority: 0, Preemptible: true},
	}, GPUAdmissionRequest{Name: "engine", VRAMMB: 10000, Priority: 10})
	if !plan.Fits || !reflect.DeepEqual(plan.Preempt, []string{"voice"}) {
		t.Fatalf("want fit after preempting voice, got %+v", plan)
	}
}

func TestGPUArbitrationWithUsageFindsModuleContainers(t *testing.T) {
	oldNames, oldFP := runningContainerNames, collectFootprintsFn
	defer func() { runningContainerNames, collectFootprintsFn = oldNames, oldFP }()
	runningContainerNames = func(string) []string { return []string{"citadel-voice", "unrelated"} }
	var asked []string
	collectFootprintsFn = func(_ context.Context, names []string) map[string]ServiceFootprint {
		asked = names
		return map[string]ServiceFootprint{"citadel-voice": {VRAMBytes: 6000 << 20, VRAMMBByGPU: map[int]int{0: 6000}}}
	}
	services := []ServiceInfo{{Name: "engine", Status: ServiceStatusRunning, Footprint: &ServiceFootprint{VRAMBytes: 20000 << 20}}}
	states := gpuArbitrationWithUsage([]GPUServiceState{{Name: "engine"}, {Name: "voice"}, {Name: "ocr"}}, services)
	if !reflect.DeepEqual(asked, []string{"citadel-voice"}) {
		t.Fatalf("footprints collected for %v, want only the running module container", asked)
	}
	if !states[0].Running || states[0].VRAMUsedMB != 20000 {
		t.Fatalf("engine state = %+v", states[0])
	}
	if !states[1].Running || states[1].VRAMUsedMB != 6000 || states[1].VRAMMBByGPU[0] != 6000 {
		t.Fatalf("module voice state = %+v, want running with 6000 MB", states[1])
	}
	if states[2].Running || states[2].VRAMUsedMB != 0 {
		t.Fatalf("stopped ocr state = %+v", states[2])
	}
	if len(services) != 1 {
		t.Fatalf("the services list must not grow, got %d", len(services))
	}
}

func TestPlanGPUAdmission_OverCommittedCardStaysSigned(t *testing.T) {
	noHeadroom := func(free int) []GPUInventory {
		return []GPUInventory{{Index: 0, TotalMB: 24576, FreeMB: free}}
	}
	cases := []struct {
		name      string
		holders   []GPUHolder
		req       GPUAdmissionRequest
		fits      bool
		preempt   []string
		shortfall int
	}{
		{
			// A higher-priority engine is still loading 20000 MB: stopping
			// voice (4000 MB) cannot cover the 18000 MB deficit.
			name: "loading higher-priority holder",
			holders: []GPUHolder{
				{Name: "engine", GPU: 0, VRAMMB: 0, ReservedMB: 20000, Priority: 10, Preemptible: true},
				{Name: "voice", GPU: 0, VRAMMB: 4000, Priority: 0, Preemptible: true},
			},
			req:       GPUAdmissionRequest{Name: "ocr", VRAMMB: 3000, Priority: 5},
			shortfall: 17000,
		},
		{
			// Stopping a partly loaded victim frees what it holds plus its
			// pending reservation: 2000 - 14000 + 15000 = 3000 MB.
			name: "partly loaded victim, too small",
			holders: []GPUHolder{
				{Name: "voice", GPU: 0, VRAMMB: 1000, ReservedMB: 15000, Priority: 0, Preemptible: true},
			},
			req:       GPUAdmissionRequest{Name: "ocr", VRAMMB: 10000, Priority: 5},
			shortfall: 7000,
		},
		{
			name: "partly loaded victim, enough",
			holders: []GPUHolder{
				{Name: "voice", GPU: 0, VRAMMB: 1000, ReservedMB: 15000, Priority: 0, Preemptible: true},
			},
			req:     GPUAdmissionRequest{Name: "ocr", VRAMMB: 3000, Priority: 5},
			fits:    true,
			preempt: []string{"voice"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := PlanGPUAdmission(noHeadroom(2000), tc.holders, tc.req)
			if plan.Fits != tc.fits || plan.ShortfallMB != tc.shortfall || !reflect.DeepEqual(plan.Preempt, tc.preempt) {
				t.Fatalf("plan = %+v, want fits=%v preempt=%v shortfall=%d", plan, tc.fits, tc.preempt, tc.shortfall)
			}
			if regexp.MustCompile(`-\d+ MB`).MatchString(plan.Reason) {
				t.Fatalf("reason must not print a negative free amount: %q", plan.Reason)
			}
			if !tc.fits && !strings.Contains(plan.Reason, "over-committed by") {
				t.Fatalf("reason must explain the over-commitment: %q", plan.Reason)
			}
		})
	}
}
