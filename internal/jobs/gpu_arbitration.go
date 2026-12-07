// internal/jobs/gpu_arbitration.go
//
// GPU arbitration: a service that declares a `gpu:` block (vram_mb, priority,
// preemptible) is admitted before it starts. status.PlanGPUAdmission decides,
// per GPU, whether it fits and which lower-priority preemptible services to
// stop first; this file executes that decision and restores the preempted
// services when the preemptor stops.
//
// Preemption state is kept apart from desired_status on purpose. A preempted
// service is tagged preempted_by=<preemptor> (plus a human-readable
// preempt_reason) BEFORE it is stopped, and its desired_status is left
// untouched: it still wants to run. RestorePreempted restarts exactly the
// services carrying the stopped preemptor's tag, except any an operator has
// since stopped (desired_status: stopped), which only lose the tag. Boot
// paths skip a tagged service while its preemptor is installed and not
// operator-stopped (cmd.servicePreemptionHeld), so a reboot or manifest
// re-apply does not undo a preemption.
package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/services"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"gopkg.in/yaml.v3"
)

const mib = 1 << 20

// neverPreemptSet is pinned_services plus every service whose gpu block sets
// preemptible: false. preemptForVRAM (the SERVICE_START path for targets
// without a gpu block) treats both as pinned. Job-scoped reservations
// (Reserve, ReserveExclusive, ReserveNamed) keep using pinned_services only.
func (m *serviceManifest) neverPreemptSet() map[string]bool {
	set := m.pinnedSet()
	for _, s := range m.Services {
		if s.GPU != nil && !s.GPU.IsPreemptible() {
			set[s.Name] = true
		}
	}
	return set
}

// gpuRequirementMB resolves how much VRAM svc needs, in MB: the gpu block's
// vram_mb, else a SERVICE_START payload budget, else the engine's own
// estimate. Zero means unknown.
func gpuRequirementMB(svc manifestService, payloadVRAMBytes uint64) int {
	if svc.GPU != nil && svc.GPU.VRAMMB > 0 {
		return svc.GPU.VRAMMB
	}
	if payloadVRAMBytes > 0 {
		return int((payloadVRAMBytes + mib - 1) / mib)
	}
	return status.EngineVRAMEstimateMB(svc.Name)
}

// gpuInventoryFrom turns collected GPU metrics into per-GPU admission input.
// Unified-memory GPUs and cards with no memory total are skipped: admission
// cannot reason about them.
func gpuInventoryFrom(gpus []status.GPUMetrics) []status.GPUInventory {
	var out []status.GPUInventory
	for _, g := range gpus {
		if g.MemoryTotalMB <= 0 || g.Unified {
			continue
		}
		free := g.MemoryFreeMB
		if free <= 0 {
			free = g.MemoryTotalMB - g.MemoryUsedMB
		}
		if free < 0 {
			free = 0
		}
		out = append(out, status.GPUInventory{
			Index: g.Index, TotalMB: g.MemoryTotalMB, FreeMB: free,
			HeadroomMB: status.GPUAdmissionHeadroomMB(g.MemoryTotalMB),
		})
	}
	return out
}

// gpuHoldersFrom lists the running services holding VRAM, one entry per GPU
// they occupy. A service's VRAM is placed by its footprint's per-GPU split;
// without one, it is placed on the only GPU of a single-GPU node and left out
// on a multi-GPU node (its location is unknown, so stopping it is not
// guaranteed to free the chosen card). Services that are not in the manifest
// cannot carry a preemption marker, so they are never preemptible.
//
// A running service with a gpu block is charged its declared peak
// (ReservedMB: vram_mb, else the engine estimate admission used for it), not
// only what it holds right now: one that has just started
// and not loaded its weights yet, or an idle engine that unloaded them, still
// needs that memory back. On a multi-GPU node, a running service with an
// unknown placement has its unallocated reservation charged to every GPU,
// as a holder that cannot be preempted there.
//
// Some running services have no measurable VRAM: a native engine (the
// footprint only follows container processes) or a container whose
// footprint did not resolve. Their memory, if loaded, is already out of the
// cards' free memory, so charging their full declaration again would count
// it twice. Instead they are credited with the cards' unattributed memory
// (used memory no measured service or app accounts for), handed out in name
// order so two of them never claim the same megabytes, and only the rest of
// each declaration is charged as pending. Unattributed memory also holds
// driver overhead and any process citadel does not manage, so this can only
// under-charge a pending load (the headroom absorbs driver overhead); it
// never charges memory that is already in use.
func gpuHoldersFrom(st *status.NodeStatus, exclude string, manifest *serviceManifest, inventory []status.GPUInventory) []status.GPUHolder {
	specs := make(map[string]*status.GPURequirement, len(manifest.Services))
	declaredMB := make(map[string]int, len(manifest.Services))
	inManifest := make(map[string]bool, len(manifest.Services))
	for _, s := range manifest.Services {
		specs[s.Name] = s.GPU
		inManifest[s.Name] = true
		if s.GPU != nil {
			// The same requirement admission reserved for it: vram_mb, else
			// the engine estimate.
			declaredMB[s.Name] = gpuRequirementMB(s, 0)
		}
	}
	pinned := manifest.pinnedSet()
	measured := func(fp *status.ServiceFootprint) bool { return fp != nil && fp.HasGPU }
	unattributed := unattributedVRAMMB(st, inventory)
	var out []status.GPUHolder
	var unmeasured []*status.ServiceInfo
	for i := range st.Services {
		s := &st.Services[i]
		if s.Name == exclude || s.Status != status.ServiceStatusRunning {
			continue
		}
		spec := specs[s.Name]
		declared := max(declaredMB[s.Name], 0)
		if !measured(s.Footprint) {
			if declared > 0 {
				unmeasured = append(unmeasured, s)
			}
			continue
		}
		base := status.GPUHolder{
			Name:        s.Name,
			Priority:    spec.PriorityOrDefault(),
			Preemptible: inManifest[s.Name] && spec.IsPreemptible() && !pinned[s.Name],
			Idle:        !status.FootprintActive(s.Footprint),
		}
		if len(s.Footprint.VRAMMBByGPU) > 0 {
			// Charge any unallocated remainder of the declaration to the GPU
			// the service uses most.
			live, top := 0, -1
			for idx, used := range s.Footprint.VRAMMBByGPU {
				live += used
				if top < 0 || used > s.Footprint.VRAMMBByGPU[top] || (used == s.Footprint.VRAMMBByGPU[top] && idx < top) {
					top = idx
				}
			}
			for idx, used := range s.Footprint.VRAMMBByGPU {
				h := base
				h.GPU, h.VRAMMB = idx, used
				if idx == top && declared > live {
					h.ReservedMB = used + declared - live
				}
				out = append(out, h)
			}
			continue
		}
		live := int(s.Footprint.VRAMBytes / mib)
		if live <= 0 && declared == 0 {
			continue
		}
		out = appendUnplacedHolder(out, base, inventory, live, declared)
	}
	sort.SliceStable(unmeasured, func(i, j int) bool { return unmeasured[i].Name < unmeasured[j].Name })
	for _, s := range unmeasured {
		spec := specs[s.Name]
		declared := max(declaredMB[s.Name], 0)
		loaded := min(declared, unattributed)
		unattributed -= loaded
		base := status.GPUHolder{
			Name:        s.Name,
			Priority:    spec.PriorityOrDefault(),
			Preemptible: inManifest[s.Name] && spec.IsPreemptible() && !pinned[s.Name],
			Idle:        true,
		}
		out = appendUnplacedHolder(out, base, inventory, loaded, declared)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].GPU < out[j].GPU
	})
	return out
}

// appendUnplacedHolder adds a holder whose VRAM has no per-GPU split: on a
// single-GPU node it sits on that card holding live MB with its declared
// reservation; on a multi-GPU node only its pending part (declared - live) is
// charged, to every card, and it cannot be preempted there.
func appendUnplacedHolder(out []status.GPUHolder, base status.GPUHolder, inventory []status.GPUInventory, live, declared int) []status.GPUHolder {
	if len(inventory) == 1 {
		h := base
		h.GPU, h.VRAMMB, h.ReservedMB = inventory[0].Index, live, declared
		return append(out, h)
	}
	if pending := declared - live; pending > 0 {
		for _, g := range inventory {
			h := base
			h.GPU, h.VRAMMB, h.ReservedMB, h.Preemptible = g.Index, 0, pending, false
			out = append(out, h)
		}
	}
	return out
}

// unattributedVRAMMB is the memory in use on the inventory's cards that no
// measured service or app footprint accounts for. Never negative.
func unattributedVRAMMB(st *status.NodeStatus, inventory []status.GPUInventory) int {
	used := 0
	for _, g := range inventory {
		used += max(g.TotalMB-g.FreeMB, 0)
	}
	for _, s := range st.Services {
		if s.Footprint != nil && s.Footprint.HasGPU {
			used -= int(s.Footprint.VRAMBytes / mib)
		}
	}
	for _, a := range st.Apps {
		if a.Footprint != nil && a.Footprint.HasGPU {
			used -= int(a.Footprint.VRAMBytes / mib)
		}
	}
	return max(used, 0)
}

// gpuAdmissionResult is admitGPUDetailed's outcome.
type gpuAdmissionResult struct {
	// handled is false for a service the legacy preemptForVRAM path keeps.
	handled bool
	// preempted lists the services this admission stopped.
	preempted []string
	// gpu is the card admission reserved, -1 when it reserved none (unknown
	// requirement, no inventory, or already running).
	gpu int
	// needMB is the requirement admission checked, 0 when unknown.
	needMB int
}

// admitGPU is admitGPUDetailed without the placement detail.
func (h *ServiceHandler) admitGPU(ctx JobContext, svc manifestService, payloadVRAMBytes uint64) (handled bool, preempted []string, err error) {
	adm, err := h.admitGPUDetailed(ctx, svc, payloadVRAMBytes)
	return adm.handled, adm.preempted, err
}

// admitGPUDetailed runs GPU admission for svc. handled is false for a
// service with no gpu block and no live preemption marker, so the caller
// keeps the legacy preemptForVRAM path. preempted lists the services this
// call stopped, so a caller whose start then fails can hand them to
// RollbackPreemption. Callers hold the GPU transition lock (beginGPUStart).
//
// An unknown requirement or an unreadable GPU inventory admits the start
// (never evict on an absent signal), with one exception: a service still
// preempted by a running preemptor is refused unless admission can prove it
// fits, so a restart of a block-less or unsized victim cannot land back on
// the GPU beside the engine that displaced it. A start that cannot fit even
// after preemption is refused with the shortfall in MB before anything is
// stopped, and so is a start that would preempt while in restart backoff.
// Each victim is verified down, and the incoming start waits for their VRAM
// to show as free before it proceeds.
func (h *ServiceHandler) admitGPUDetailed(ctx JobContext, svc manifestService, payloadVRAMBytes uint64) (gpuAdmissionResult, error) {
	res := gpuAdmissionResult{gpu: -1}
	if !needsGPUArbitration(svc) {
		return res, nil
	}
	res.handled = true
	if err := svc.GPU.Validate(); err != nil {
		return res, fmt.Errorf("cannot start %s: %w", svc.Name, err)
	}
	manifest, err := h.loadManifest()
	if err != nil {
		return res, fmt.Errorf("cannot start %s: load manifest for GPU admission: %w", svc.Name, err)
	}
	held := svc.PreemptedBy != "" && h.preemptorHolds(manifest, svc.PreemptedBy)
	unproven := func(why string) (gpuAdmissionResult, error) {
		if held {
			return res, &GPUAdmissionError{Service: svc.Name, Reason: fmt.Sprintf(
				"cannot start %s: it was preempted for the GPU by %s, which is still running, and %s; stop %s first or declare gpu.vram_mb",
				svc.Name, svc.PreemptedBy, why, svc.PreemptedBy)}
		}
		if svc.GPU == nil {
			return gpuAdmissionResult{gpu: -1}, nil // stale marker, no block: legacy path
		}
		ctx.Log("info", "     - [gpu] %s; admission skipped for %s", why, svc.Name)
		return res, nil
	}
	if svc.GPU == nil {
		return unproven("it declares no gpu block")
	}
	need := gpuRequirementMB(svc, payloadVRAMBytes)
	if need <= 0 {
		return unproven("its VRAM requirement is unknown")
	}
	st, err := h.collectNodeStatusForAdmission(manifest)
	if err != nil {
		return unproven(fmt.Sprintf("node status is unavailable (%v)", err))
	}
	inventory := gpuInventoryFrom(st.GPU)
	if len(inventory) == 0 {
		return unproven("no GPU memory is reported")
	}
	for _, s := range st.Services {
		if s.Name == svc.Name && s.Status == status.ServiceStatusRunning {
			return res, nil // already holds its VRAM
		}
	}
	plan := status.PlanGPUAdmission(inventory, gpuHoldersFrom(st, svc.Name, manifest, inventory), status.GPUAdmissionRequest{
		Name:     svc.Name,
		VRAMMB:   need,
		Priority: svc.GPU.Priority,
	})
	if !plan.Fits {
		return res, &GPUAdmissionError{Service: svc.Name, ShortfallMB: plan.ShortfallMB, Reason: plan.Reason}
	}
	if len(plan.Preempt) > 0 {
		if until := h.gpuBackoffUntil(svc.Name); !until.IsZero() {
			return res, &GPUAdmissionError{Service: svc.Name, Reason: fmt.Sprintf(
				"cannot start %s: its last start after preempting other services failed; it will not preempt %s again before %s",
				svc.Name, strings.Join(plan.Preempt, ", "), until.Format(time.RFC3339))}
		}
	}
	res.gpu, res.needMB = plan.GPU, need
	ctx.Log("info", "     - [gpu] %s", plan.Reason)
	var preempted []string
	for _, victim := range plan.Preempt {
		// Record first, then stop: a crash between the two leaves a tagged
		// service that a restore or the next boot can still recover.
		if err := h.setPreemptedMarkersInManifestFile(victim, svc.Name, plan.Reason); err != nil {
			err = fmt.Errorf("cannot start %s: could not record preemption of %s: %w", svc.Name, victim, err)
			return res, errors.Join(err, h.RollbackPreemption(ctx, svc.Name, preempted))
		}
		ctx.Log("info", "     - [gpu] stopping %s for %s", victim, svc.Name)
		preempted = append(preempted, victim)
		if err := h.stopVictim(ctx, victim); err != nil {
			err = fmt.Errorf("cannot start %s: failed to preempt %s: %w", svc.Name, victim, err)
			return res, errors.Join(err, h.RollbackPreemption(ctx, svc.Name, preempted))
		}
	}
	if len(preempted) > 0 {
		if err := h.waitForGPURelease(ctx, manifest, svc, need); err != nil {
			err = &GPUAdmissionError{Service: svc.Name, Reason: fmt.Sprintf("cannot start %s: %v", svc.Name, err)}
			return res, errors.Join(err, h.RollbackPreemption(ctx, svc.Name, preempted))
		}
	}
	res.preempted = preempted
	return res, nil
}

// GPUAdmissionError is a start refused by GPU admission: the service does not
// fit on any GPU even after every eligible preemption, or it is still held
// down by a running preemptor. Boot paths treat it as a skip rather than a
// fatal error.
type GPUAdmissionError struct {
	Service     string
	ShortfallMB int
	Reason      string
}

func (e *GPUAdmissionError) Error() string { return e.Reason }

// RollbackPreemption restarts victims that admission stopped for by when
// by's own start then failed, highest priority first, and clears their
// markers. A victim an operator has stopped in the meantime only loses its
// marker. It starts them without taking the held-service guard: callers are
// either already inside it (CLI starts) or restoring the state that existed
// before this start. Failures keep the marker; the next boot's
// RestoreStalePreemptions retries.
func (h *ServiceHandler) RollbackPreemption(ctx JobContext, by string, victims []string) error {
	if len(victims) == 0 {
		return nil
	}
	ordered := make([]manifestService, 0, len(victims))
	manifest, mErr := h.loadManifest()
	for _, name := range victims {
		svc := manifestService{Name: name}
		if mErr == nil {
			if found, ok := h.findService(manifest, name); ok {
				svc = found
			}
		}
		ordered = append(ordered, svc)
	}
	sortVictimsForRestart(ordered)
	var errs []error
	for _, svc := range ordered {
		name := svc.Name
		if strings.EqualFold(strings.TrimSpace(svc.DesiredStatus), "stopped") {
			ctx.Log("info", "     - [gpu] %s did not start; %s stays stopped (operator stop)", by, name)
			if err := h.setPreemptedMarkersInManifestFile(name, "", ""); err != nil {
				errs = append(errs, fmt.Errorf("clear preemption marker on %s: %w", name, err))
			}
			continue
		}
		ctx.Log("info", "     - [gpu] %s did not start; restarting %s", by, name)
		if err := h.startByNameCtx(ctx, name); err != nil {
			errs = append(errs, fmt.Errorf("restart %s after failed start of %s: %w", name, by, err))
			continue
		}
		if err := h.setPreemptedMarkersInManifestFile(name, "", ""); err != nil {
			errs = append(errs, fmt.Errorf("clear preemption marker on %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// RestoreStalePreemptions restores services whose preemptor no longer holds
// the GPU: it is gone from the manifest, operator-stopped, or not running
// (for example its own start failed at boot). Boot paths call it after
// starting the manifest, outside the held-service guard.
func (h *ServiceHandler) RestoreStalePreemptions(ctx JobContext) ([]string, error) {
	manifest, err := h.loadManifest()
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	seen := map[string]bool{}
	var restored []string
	var errs []error
	for _, s := range manifest.Services {
		by := s.PreemptedBy
		if by == "" || seen[by] {
			continue
		}
		seen[by] = true
		if h.preemptorHolds(manifest, by) {
			continue
		}
		r, err := h.RestorePreempted(ctx, by)
		restored = append(restored, r...)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return restored, errors.Join(errs...)
}

// ServiceRunning reports whether the named manifest service is running.
func (h *ServiceHandler) ServiceRunning(name string) bool {
	manifest, err := h.loadManifest()
	if err != nil {
		return false
	}
	svc, ok := h.findService(manifest, name)
	return ok && h.serviceRunning(svc)
}

// preemptorHolds reports whether by still holds the GPU it preempted for: it
// is in the manifest, not operator-stopped, and running.
func (h *ServiceHandler) preemptorHolds(manifest *serviceManifest, by string) bool {
	svc, ok := h.findService(manifest, by)
	if !ok || strings.EqualFold(strings.TrimSpace(svc.DesiredStatus), "stopped") {
		return false
	}
	return h.serviceRunning(svc)
}

// serviceRunning reports whether a manifest service is running, through the
// serviceRunningFn test seam or the SERVICE_STATUS probe.
func (h *ServiceHandler) serviceRunning(svc manifestService) bool {
	if h.serviceRunningFn != nil {
		return h.serviceRunningFn(svc.Name)
	}
	out, err := h.serviceStatus(context.Background(), svc)
	if err != nil {
		return false
	}
	var parsed serviceResult
	return json.Unmarshal(out, &parsed) == nil && parsed.Running
}

// collectNodeStatusForAdmission collects node status with the manifest's
// services listed, so module services that are not embedded engines still
// appear (with footprints) as GPU holders. Tests inject collectStatus.
func (h *ServiceHandler) collectNodeStatusForAdmission(manifest *serviceManifest) (*status.NodeStatus, error) {
	if h.collectStatus != nil {
		return h.collectStatus()
	}
	if manifest == nil {
		loaded, err := h.loadManifest()
		if err != nil {
			loaded = &serviceManifest{}
		}
		manifest = loaded
	}
	var configs []status.ServiceConfig
	var natives []manifestService
	for _, s := range manifest.Services {
		if s.GPU != nil && h.resolveKind(s) == "native" {
			natives = append(natives, s)
		}
		if s.ComposeFile == "" {
			continue
		}
		path := s.ComposeFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(h.ConfigDir, path)
		}
		configs = append(configs, status.ServiceConfig{Name: s.Name, Type: s.Type, ComposeFile: path})
	}
	st, err := status.NewCollector(status.CollectorConfig{ConfigDir: h.ConfigDir, Services: configs}).Collect()
	if err != nil {
		return st, err
	}
	serving := h.nativeServiceServingFn
	if serving == nil {
		serving = services.IsNativeServiceServing
	}
	addServingNatives(st, natives, serving)
	return st, nil
}

// addServingNatives reports each native service with a gpu block that serves
// but that the collector did not report running: one without a compose file
// is not in the manifest-driven list at all, and one whose compose status
// errored would otherwise hide. Such a service has no footprint (it is not a
// container); gpuHoldersFrom accounts for its VRAM from the cards' usage.
func addServingNatives(st *status.NodeStatus, natives []manifestService, serving func(string) bool) {
	at := make(map[string]int, len(st.Services))
	for i, s := range st.Services {
		at[s.Name] = i
	}
	for _, svc := range natives {
		i, seen := at[svc.Name]
		if seen && st.Services[i].Status == status.ServiceStatusRunning {
			continue
		}
		if !serving(svc.Name) {
			continue
		}
		if seen {
			st.Services[i].Status = status.ServiceStatusRunning
			continue
		}
		at[svc.Name] = len(st.Services)
		st.Services = append(st.Services, status.ServiceInfo{
			Name: svc.Name, Type: svc.Type, Port: svc.Port,
			Status: status.ServiceStatusRunning, Health: status.HealthStatusOK,
		})
	}
}

// ClearPreemption removes name's preemption markers after it started
// successfully or an operator acted on it. A service without markers is left
// untouched so the manifest is not rewritten needlessly.
func (h *ServiceHandler) ClearPreemption(name string) error {
	manifest, err := h.loadManifest()
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	svc, ok := h.findService(manifest, name)
	if !ok || (svc.PreemptedBy == "" && svc.PreemptReason == "") {
		return nil
	}
	return h.setPreemptedMarkersInManifestFile(name, "", "")
}

// RestorePreempted restarts every service preempted by releasedBy, which has
// just stopped. A tagged service an operator has stopped since
// (desired_status: stopped) only loses its tag: an operator stop is never
// undone. Restores run highest priority first, and each goes through GPU
// admission again at its own priority. A failed restore keeps its tag and is
// reported in the error; the other services are still attempted.
func (h *ServiceHandler) RestorePreempted(ctx JobContext, releasedBy string) ([]string, error) {
	releasedBy = strings.TrimSpace(releasedBy)
	if releasedBy == "" {
		return nil, nil
	}
	manifest, err := h.loadManifest()
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("restore preempted services: %w", err)
	}
	var victims []manifestService
	for _, s := range manifest.Services {
		if s.PreemptedBy == releasedBy {
			victims = append(victims, s)
		}
	}
	sortVictimsForRestart(victims)
	if len(victims) > 0 {
		// The stopped preemptor's memory can take a moment to show as free.
		h.waitForServiceRelease(ctx, releasedBy)
	}
	var restored []string
	var errs []string
	for _, v := range victims {
		// The waits above and earlier restores take time: act on the
		// victim's current entry, not the snapshot. One an operator removed,
		// or another service has preempted since, is no longer ours.
		s, ok := h.currentPreemptedBy(v.Name, releasedBy)
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(s.DesiredStatus), "stopped") {
			if err := h.clearPreemptionIfBy(s.Name, releasedBy); err != nil {
				errs = append(errs, fmt.Sprintf("%s: clear preemption marker: %v", s.Name, err))
			}
			ctx.Log("info", "     - [gpu] %s stays stopped (operator stop); preemption by %s cleared", s.Name, releasedBy)
			continue
		}
		if err := h.restoreWhenReleased(ctx, s.Name); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", s.Name, err))
			ctx.Log("warning", "     - [gpu] could not restore %s after %s stopped: %v", s.Name, releasedBy, err)
			continue
		}
		if err := h.clearPreemptionIfBy(s.Name, releasedBy); err != nil {
			errs = append(errs, fmt.Sprintf("%s: restored but could not clear preemption marker: %v", s.Name, err))
			continue
		}
		restored = append(restored, s.Name)
		ctx.Log("info", "     - [gpu] restored %s after %s stopped", s.Name, releasedBy)
	}
	if len(errs) > 0 {
		return restored, fmt.Errorf("restore services preempted by %s: %s", releasedBy, strings.Join(errs, "; "))
	}
	return restored, nil
}

// currentPreemptedBy re-reads name from the manifest and returns it only
// while it is still marked preempted by by.
func (h *ServiceHandler) currentPreemptedBy(name, by string) (manifestService, bool) {
	manifest, err := h.loadManifest()
	if err != nil {
		return manifestService{}, false
	}
	svc, ok := h.findService(manifest, name)
	if !ok || strings.TrimSpace(svc.PreemptedBy) != by {
		return manifestService{}, false
	}
	return svc, true
}

// clearPreemptionIfBy clears name's preemption markers only while they still
// name by, so a restore never erases a newer preemption by another service.
// A marker already cleared (the restored start's own commit) is left alone.
func (h *ServiceHandler) clearPreemptionIfBy(name, by string) error {
	if _, ok := h.currentPreemptedBy(name, by); !ok {
		return nil
	}
	return h.setPreemptedMarkersInManifestFile(name, "", "")
}

// restoreWhenReleased restores name, retrying for up to gpuReleaseWait a GPU
// admission refusal (right after the preemptor stops, the driver may not
// report its memory as free yet) and a busy reservation lock (another local
// start holds it, possibly through its own GPU transition). A restore that
// still fails keeps its marker for the next boot's stale sweep.
func (h *ServiceHandler) restoreWhenReleased(ctx JobContext, name string) error {
	deadline := h.gpuNow().Add(gpuReleaseWait)
	for {
		err := h.restoreByName(name)
		var refused *GPUAdmissionError
		retry := err != nil && (errors.As(err, &refused) || strings.Contains(err.Error(), "already in progress"))
		if !retry || !h.gpuNow().Before(deadline) || ctx.Context().Err() != nil {
			return err
		}
		h.gpuSleep(gpuTransitionPoll)
	}
}

// restoreByName starts a preempted service through the guarded start path
// (fine-tune holds still apply), or the startServiceFn test seam.
func (h *ServiceHandler) restoreByName(name string) error {
	if h.startServiceFn != nil {
		return h.startServiceFn(name)
	}
	return h.StartServiceByName(name)
}

// GPUArbitrationStates reports, for the heartbeat and `citadel status`, every
// manifest service that declares a gpu block or carries a preemption marker.
// VRAMUsedMB and GPU are left for the caller to fill from live footprints.
func (h *ServiceHandler) GPUArbitrationStates() ([]status.GPUServiceState, error) {
	manifest, err := h.loadManifest()
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return gpuArbitrationStatesFrom(manifest), nil
}

func gpuArbitrationStatesFrom(manifest *serviceManifest) []status.GPUServiceState {
	never := manifest.neverPreemptSet()
	var out []status.GPUServiceState
	for _, s := range manifest.Services {
		if s.GPU == nil && s.PreemptedBy == "" {
			continue
		}
		st := status.GPUServiceState{
			Name:           s.Name,
			Priority:       s.GPU.PriorityOrDefault(),
			Preemptible:    !never[s.Name],
			VRAMReservedMB: gpuRequirementMB(s, 0),
			PreemptedBy:    s.PreemptedBy,
			PreemptReason:  s.PreemptReason,
		}
		if strings.EqualFold(strings.TrimSpace(s.DesiredStatus), "stopped") {
			st.OperatorStopped = true
		}
		out = append(out, st)
	}
	return out
}

// setPreemptedMarkersInManifestFile sets (by != "") or clears (by == "") the
// preempted_by / preempt_reason markers on a service, by yaml.Node surgery so
// every field the jobs structs do not model survives. desired_status is not
// touched.
func (h *ServiceHandler) setPreemptedMarkersInManifestFile(name, by, reason string) error {
	path := filepath.Join(h.ConfigDir, "citadel.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("unexpected manifest structure in %s", path)
	}
	root := doc.Content[0]
	var servicesSeq *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "services" {
			servicesSeq = root.Content[i+1]
			break
		}
	}
	found := false
	if servicesSeq != nil && servicesSeq.Kind == yaml.SequenceNode {
		for _, item := range servicesSeq.Content {
			if item.Kind != yaml.MappingNode {
				continue
			}
			for j := 0; j+1 < len(item.Content); j += 2 {
				if item.Content[j].Value == "name" && item.Content[j+1].Value == name {
					found = true
					break
				}
			}
			if !found {
				continue
			}
			if by == "" {
				reason = ""
			}
			setManifestScalarField(item, "preempted_by", by)
			setManifestScalarField(item, "preempt_reason", reason)
			break
		}
	}
	if !found {
		return fmt.Errorf("service %q not found in manifest", name)
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	return h.writeManifestBytes(path, buf.Bytes())
}

// stopSucceeded reports whether a serviceStop result describes a completed
// stop: no error, and not still running (an adopted or host-managed engine
// reports Running with no error, and still holds its GPU).
func stopSucceeded(result []byte) bool {
	var parsed serviceResult
	if len(result) == 0 || json.Unmarshal(result, &parsed) != nil {
		return false
	}
	return parsed.Error == "" && !parsed.Running
}
