package status

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// GPURequirement is a service's optional `gpu:` block in citadel.yaml:
//
//	gpu:
//	  vram_mb: 20000     # 0/absent: use the engine's own estimate where known
//	  priority: 10       # default 0; higher wins
//	  preemptible: false # default true
//
// A service that declares it is admitted by PlanGPUAdmission before it
// starts: lower-priority preemptible services on the chosen GPU are stopped
// to make room, and the start is refused (with the shortfall in MB) when it
// still cannot fit. A service with no block keeps the legacy behavior and is
// treated as priority 0, preemptible, when another service is admitted.
type GPURequirement struct {
	VRAMMB      int   `yaml:"vram_mb,omitempty" json:"vram_mb,omitempty"`
	Priority    int   `yaml:"priority,omitempty" json:"priority,omitempty"`
	Preemptible *bool `yaml:"preemptible,omitempty" json:"preemptible,omitempty"`
}

// IsPreemptible reports the effective preemptible flag: true unless the block
// explicitly sets preemptible: false. A nil block is preemptible.
func (r *GPURequirement) IsPreemptible() bool {
	if r == nil || r.Preemptible == nil {
		return true
	}
	return *r.Preemptible
}

// PriorityOrDefault returns the declared priority, or 0 for a nil block.
func (r *GPURequirement) PriorityOrDefault() int {
	if r == nil {
		return 0
	}
	return r.Priority
}

// Validate rejects values admission cannot reason about.
func (r *GPURequirement) Validate() error {
	if r == nil {
		return nil
	}
	if r.VRAMMB < 0 {
		return fmt.Errorf("gpu.vram_mb must be >= 0, got %d", r.VRAMMB)
	}
	return nil
}

// GPUInventory is one GPU's capacity as admission sees it.
type GPUInventory struct {
	Index   int
	TotalMB int
	FreeMB  int
	// HeadroomMB is kept free on top of every request on this card, for CUDA
	// context, KV cache growth and allocator fragmentation that a declared
	// vram_mb does not cover. See GPUAdmissionHeadroomMB.
	HeadroomMB int
}

// GPUAdmissionHeadroomMB is the safety margin admission keeps free on a card
// of totalMB: 5% of the card, at least 512 MB and at most 2048 MB.
func GPUAdmissionHeadroomMB(totalMB int) int {
	h := totalMB / 20
	if h < 512 {
		h = 512
	}
	if h > 2048 {
		h = 2048
	}
	return h
}

// GPUHolder is a running service holding VRAM on one GPU.
type GPUHolder struct {
	Name   string
	GPU    int
	VRAMMB int
	// ReservedMB is the holder's declared peak on this GPU (its gpu.vram_mb).
	// When it exceeds VRAMMB, the difference is VRAM the holder has not
	// allocated yet (still loading weights, or an idle engine that unloaded
	// them) but will: admission charges it against the card's free memory,
	// and stopping the holder credits max(VRAMMB, ReservedMB).
	ReservedMB int
	Priority   int
	// Preemptible is the effective flag: false for preemptible: false and for
	// services in pinned_services.
	Preemptible bool
	// Idle orders victims of equal priority (idle first). Never a gate.
	Idle bool
}

// GPUAdmissionRequest is the service asking to start.
type GPUAdmissionRequest struct {
	Name     string
	VRAMMB   int
	Priority int
}

// GPUAdmission is PlanGPUAdmission's decision.
type GPUAdmission struct {
	// Fits reports whether the request can start, after stopping Preempt.
	Fits bool
	// GPU is the chosen GPU index when Fits (the closest-fitting one when
	// not). -1 when the request declared no requirement.
	GPU int
	// Preempt lists services on GPU to stop, in order. Empty on refusal:
	// nothing is stopped for a start that would be refused anyway.
	Preempt []string
	// ShortfallMB is how far the best GPU stays short after every eligible
	// preemption. Zero when Fits.
	ShortfallMB int
	// Blocked names holders on the best GPU that this request may not
	// preempt (equal/higher priority or not preemptible). Set on refusal.
	Blocked []string
	// Reason is a human-readable explanation for logs and errors.
	Reason string
}

// PlanGPUAdmission decides whether req fits on one of gpus, and which
// lower-priority preemptible holders to stop first. Pure: no I/O.
//
// Contract:
//   - req.VRAMMB <= 0 is an unknown requirement: Fits, no preemption.
//   - The request must fit together with the card's HeadroomMB.
//   - Free memory is the card's reported free memory minus every running
//     holder's unallocated reservation (ReservedMB - VRAMMB when positive),
//     so a service that started but has not loaded yet still counts. It may
//     be negative (the card is over-committed) and is never clamped: a
//     victim's credit, max(ReservedMB, VRAMMB), is exactly what its stop
//     adds back to that signed figure.
//   - A holder is eligible only when it is Preemptible AND its priority is
//     strictly lower than req.Priority. Equal priority never preempts, so a
//     preempted service restarted at its own priority cannot evict the
//     service that displaced it.
//   - Each GPU is judged on its own. Stopping a holder frees VRAM only on the
//     GPU it occupies.
//   - Victims are taken lowest priority first, then idle first, then largest
//     first, then by name, until the request fits.
//   - Among GPUs that fit, the one needing the fewest preemptions wins, then
//     the one freeing the least VRAM, then the lowest index.
//   - When no GPU fits, nothing is preempted and ShortfallMB/Reason describe
//     the closest GPU.
func PlanGPUAdmission(gpus []GPUInventory, holders []GPUHolder, req GPUAdmissionRequest) GPUAdmission {
	if req.VRAMMB <= 0 {
		return GPUAdmission{Fits: true, GPU: -1, Reason: fmt.Sprintf("%s declares no VRAM requirement; admission skipped", req.Name)}
	}
	if len(gpus) == 0 {
		return GPUAdmission{
			GPU:         -1,
			ShortfallMB: req.VRAMMB,
			Reason:      fmt.Sprintf("cannot start %s: needs %d MB of VRAM but no GPU is visible; short by %d MB", req.Name, req.VRAMMB, req.VRAMMB),
		}
	}

	type option struct {
		gpu         GPUInventory
		stop        []string
		freedMB     int
		shortfallMB int
		reclaimMB   int
		blocked     []string
		blockedDesc []string
	}
	var best *option
	better := func(a, b *option) bool {
		if b == nil {
			return true
		}
		aFits, bFits := a.shortfallMB == 0, b.shortfallMB == 0
		if aFits != bFits {
			return aFits
		}
		if !aFits {
			if a.shortfallMB != b.shortfallMB {
				return a.shortfallMB < b.shortfallMB
			}
			return a.gpu.Index < b.gpu.Index
		}
		if len(a.stop) != len(b.stop) {
			return len(a.stop) < len(b.stop)
		}
		if a.freedMB != b.freedMB {
			return a.freedMB < b.freedMB
		}
		return a.gpu.Index < b.gpu.Index
	}

	held := func(h GPUHolder) int {
		if h.ReservedMB > h.VRAMMB {
			return h.ReservedMB
		}
		return h.VRAMMB
	}
	freeOf := map[int]int{}
	for _, g := range gpus {
		free := g.FreeMB
		for _, h := range holders {
			if h.GPU == g.Index && h.ReservedMB > h.VRAMMB {
				free -= h.ReservedMB - max(h.VRAMMB, 0)
			}
		}
		// Keep free signed: a card whose holders' unallocated reservations
		// exceed its free memory is over-committed, and stopping a victim
		// only pays back part of that deficit. Clamping here would credit
		// the deficit twice.
		freeOf[g.Index] = free
		need := req.VRAMMB + max(g.HeadroomMB, 0)
		opt := &option{gpu: g}
		var eligible []GPUHolder
		for _, h := range holders {
			if h.GPU != g.Index || held(h) <= 0 {
				continue
			}
			if h.Preemptible && h.Priority < req.Priority {
				eligible = append(eligible, h)
				continue
			}
			opt.blocked = append(opt.blocked, h.Name)
			if !h.Preemptible {
				opt.blockedDesc = append(opt.blockedDesc, fmt.Sprintf("%s (not preemptible)", h.Name))
			} else {
				opt.blockedDesc = append(opt.blockedDesc, fmt.Sprintf("%s (priority %d)", h.Name, h.Priority))
			}
		}
		sort.SliceStable(eligible, func(i, j int) bool {
			a, b := eligible[i], eligible[j]
			if a.Priority != b.Priority {
				return a.Priority < b.Priority
			}
			if a.Idle != b.Idle {
				return a.Idle
			}
			if held(a) != held(b) {
				return held(a) > held(b)
			}
			return a.Name < b.Name
		})
		for _, h := range eligible {
			opt.reclaimMB += held(h)
		}
		if free < need {
			for _, h := range eligible {
				if free+opt.freedMB >= need {
					break
				}
				opt.stop = append(opt.stop, h.Name)
				opt.freedMB += held(h)
			}
		}
		if gap := need - free - opt.freedMB; gap > 0 {
			opt.shortfallMB = gap
		}
		if better(opt, best) {
			best = opt
		}
	}

	g := best.gpu
	free := freeOf[g.Index]
	required := fmt.Sprintf("%d MB required + %d MB headroom", req.VRAMMB, max(g.HeadroomMB, 0))
	if best.shortfallMB == 0 {
		plan := GPUAdmission{Fits: true, GPU: g.Index, Preempt: best.stop}
		if len(best.stop) == 0 {
			plan.Reason = fmt.Sprintf("%s fits on GPU %d: %s >= %s", req.Name, g.Index, describeFreeMB(free), required)
		} else {
			plan.Reason = fmt.Sprintf("preempted by %s (priority %d) to free %d MB on GPU %d (%s + %d MB reclaimed >= %s)",
				req.Name, req.Priority, best.freedMB, g.Index, describeFreeMB(free), best.freedMB, required)
		}
		return plan
	}

	sort.Strings(best.blocked)
	sort.Strings(best.blockedDesc)
	reason := fmt.Sprintf("cannot start %s: needs %s on one GPU; best is GPU %d with %s + %d MB reclaimable from lower-priority preemptible services; short by %d MB",
		req.Name, required, g.Index, describeFreeMB(free), best.reclaimMB, best.shortfallMB)
	if len(best.blockedDesc) > 0 {
		reason += "; held by " + strings.Join(best.blockedDesc, ", ")
	}
	return GPUAdmission{
		GPU:         g.Index,
		ShortfallMB: best.shortfallMB,
		Blocked:     best.blocked,
		Reason:      reason,
	}
}

// describeFreeMB renders a card's effective free memory (reported free minus
// unallocated reservations) for plan reasons. A negative value is shown as
// an over-commitment rather than as a negative amount of free memory.
func describeFreeMB(free int) string {
	if free < 0 {
		return fmt.Sprintf("0 MB free (over-committed by %d MB of reservations not yet loaded)", -free)
	}
	return fmt.Sprintf("%d MB free", free)
}

// GPUServiceState is one service's GPU arbitration state, as reported on the
// heartbeat (NodeStatus.GPUArbitration) and by `citadel status`.
type GPUServiceState struct {
	Name        string `json:"name"`
	Priority    int    `json:"priority"`
	Preemptible bool   `json:"preemptible"`
	// VRAMReservedMB is what admission reserves for the service: gpu.vram_mb,
	// else the engine estimate. 0 when unknown.
	VRAMReservedMB int `json:"vram_reserved_mb,omitempty"`
	// VRAMUsedMB / VRAMMBByGPU are the live footprint of a running service.
	VRAMUsedMB  int         `json:"vram_used_mb,omitempty"`
	VRAMMBByGPU map[int]int `json:"vram_mb_by_gpu,omitempty"`
	Running     bool        `json:"running"`
	// OperatorStopped is desired_status: stopped. Preemption and restore never
	// change it.
	OperatorStopped bool `json:"operator_stopped,omitempty"`
	// PreemptedBy / PreemptReason are set while the service is held down by
	// GPU admission for a higher-priority service.
	PreemptedBy   string `json:"preempted_by,omitempty"`
	PreemptReason string `json:"preempt_reason,omitempty"`
}

// AttachGPUUsage fills each state's Running and live VRAM fields from the
// collected services. It returns states for chaining; nil stays nil.
func AttachGPUUsage(states []GPUServiceState, services []ServiceInfo) []GPUServiceState {
	if len(states) == 0 {
		return nil
	}
	byName := make(map[string]*ServiceInfo, len(services))
	for i := range services {
		byName[services[i].Name] = &services[i]
	}
	for i := range states {
		svc, ok := byName[states[i].Name]
		if !ok {
			continue
		}
		states[i].Running = svc.Status == ServiceStatusRunning
		if svc.Footprint != nil {
			states[i].VRAMUsedMB = int(svc.Footprint.VRAMBytes / (1 << 20))
			states[i].VRAMMBByGPU = svc.Footprint.VRAMMBByGPU
		}
	}
	return states
}

// collectFootprintsFn is CollectFootprints, swappable in tests.
var collectFootprintsFn = CollectFootprints

// gpuArbitrationWithUsage attaches live usage to the arbitration states. The
// heartbeat collector lists only embedded engines in services, so a module
// or custom service with a gpu block is looked up here by its container
// ("citadel-<name>" or "<name>") and given a footprint of its own. These
// lookups feed only the arbitration states; the services list is unchanged.
func gpuArbitrationWithUsage(states []GPUServiceState, services []ServiceInfo) []GPUServiceState {
	if len(states) == 0 {
		return nil
	}
	known := make(map[string]bool, len(services))
	for _, s := range services {
		known[s.Name] = true
	}
	var missing []string
	for _, st := range states {
		if !known[st.Name] {
			missing = append(missing, st.Name)
		}
	}
	if len(missing) == 0 {
		return AttachGPUUsage(states, services)
	}
	running := map[string]bool{}
	for _, cn := range runningContainerNames(containerRuntimeBin()) {
		running[cn] = true
	}
	owner := map[string]string{}
	var names []string
	for _, name := range missing {
		for _, cn := range serviceContainerNames(name) {
			if running[cn] {
				owner[cn] = name
				names = append(names, cn)
				break
			}
		}
	}
	all := append([]ServiceInfo(nil), services...)
	if len(names) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), footprintCollectTimeout)
		fps := collectFootprintsFn(ctx, names)
		cancel()
		for _, cn := range names {
			info := ServiceInfo{Name: owner[cn], Status: ServiceStatusRunning}
			if fp, ok := fps[cn]; ok {
				fpCopy := fp
				info.Footprint = &fpCopy
			}
			all = append(all, info)
		}
	}
	return AttachGPUUsage(states, all)
}
