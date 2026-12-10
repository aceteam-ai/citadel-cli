// internal/jobs/gpu_transition.go
//
// The GPU transition around an admitted start: a node-wide lock held from
// admission through the start and its placement check, verified victim
// stops, a wait for the stopped victims' VRAM to come back, the post-start
// placement check, and a restart backoff for starts that keep failing after
// preempting. gpu_arbitration.go owns the admission decision itself.
package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/finetunesafety"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

const (
	// gpuTransitionLockWait bounds how long a start waits for another GPU
	// transition (its admission, start and placement check) to finish.
	gpuTransitionLockWait = 3 * time.Minute
	// gpuTransitionPoll is the retry interval for the lock and the VRAM polls.
	gpuTransitionPoll = 2 * time.Second
	// gpuReleaseWait bounds the wait for stopped services' VRAM to show as
	// free in nvidia-smi before the incoming service starts (or a preempted
	// service is restored).
	gpuReleaseWait = 30 * time.Second
	// gpuSettleWindow is how long the post-start check watches a service
	// admitted onto a GPU for an early exit (CUDA OOM, crash while loading)
	// or for its VRAM to appear on the chosen card.
	gpuSettleWindow = 15 * time.Second
	// gpuBackoffBase / gpuBackoffMax bound the wait between preempting starts
	// of a service whose previous preempting start failed.
	gpuBackoffBase = 30 * time.Second
	gpuBackoffMax  = 15 * time.Minute
)

// gpuTransitionKey marks a JobContext whose goroutine already holds the GPU
// transition lock, so a rollback start inside the transition does not wait
// on its own lock.
type gpuTransitionKey struct{}

func gpuTransitionHeld(ctx JobContext) bool {
	return ctx.Context().Value(gpuTransitionKey{}) != nil
}

func gpuArbitrationDir(configDir string) string {
	return filepath.Join(configDir, "gpu-arbitration")
}

// needsGPUArbitration reports whether a start of svc goes through GPU
// admission: it declares a gpu block or carries a preemption marker.
func needsGPUArbitration(svc manifestService) bool {
	return svc.GPU != nil || svc.PreemptedBy != ""
}

func (h *ServiceHandler) gpuNow() time.Time {
	if h.gpuNowFn != nil {
		return h.gpuNowFn()
	}
	return time.Now()
}

func (h *ServiceHandler) gpuSleep(d time.Duration) {
	if h.gpuSleepFn != nil {
		h.gpuSleepFn(d)
		return
	}
	time.Sleep(d)
}

// acquireGPUTransition takes the node-wide GPU transition lock unless ctx
// already holds it. The returned context carries the held marker; release is
// never nil.
//
// Lock order: a CLI or boot start already holds the fine-tune reservation
// lock (withLocalServiceStartGuard) when it gets here, so this lock is always
// taken second. Nothing that holds it takes the reservation lock: rollback
// starts use the unchecked start path.
func (h *ServiceHandler) acquireGPUTransition(ctx JobContext) (JobContext, func(), error) {
	if gpuTransitionHeld(ctx) {
		return ctx, func() {}, nil
	}
	waitCtx, cancel := context.WithTimeout(ctx.Context(), gpuTransitionLockWait)
	defer cancel()
	release, err := finetunesafety.AcquireExclusiveWait(waitCtx, gpuArbitrationDir(h.ConfigDir), gpuTransitionPoll)
	if err != nil {
		return ctx, func() {}, fmt.Errorf("another GPU start or stop is still in progress: %w", err)
	}
	held := ctx
	held.Ctx = context.WithValue(ctx.Context(), gpuTransitionKey{}, true)
	var once sync.Once
	return held, func() { once.Do(func() { _ = release() }) }, nil
}

// gpuStartTx is one admitted start. Begin it before the start, call commit
// once the start succeeded and abort on every other way out (abort after
// commit is a no-op). It holds the GPU transition lock until commit or abort.
type gpuStartTx struct {
	h       *ServiceHandler
	ctx     JobContext
	svc     manifestService
	adm     gpuAdmissionResult
	release func()
	done    bool
	// crashed is set when confirm saw the service exit after it started: a
	// container under a restart policy may be back up by the time abort
	// runs, so abort stops it instead of asking whether it is running.
	crashed bool
}

// beginGPUStart takes the transition lock and runs admission for svc. A nil
// tx (with a nil error) means svc does not go through GPU admission and the
// caller keeps the legacy path.
func (h *ServiceHandler) beginGPUStart(ctx JobContext, svc manifestService, payloadVRAMBytes uint64) (*gpuStartTx, error) {
	if !needsGPUArbitration(svc) {
		return nil, nil
	}
	held, release, err := h.acquireGPUTransition(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot start %s: %w", svc.Name, err)
	}
	adm, err := h.admitGPUDetailed(held, svc, payloadVRAMBytes)
	if err != nil {
		release()
		return nil, err
	}
	if !adm.handled {
		release()
		return nil, nil
	}
	return &gpuStartTx{h: h, ctx: held, svc: svc, adm: adm, release: release}, nil
}

// confirm is the post-start placement check. It fails only when the service
// was seen running and then exits during the settle window (a crash or CUDA
// OOM while loading), so the caller's abort restores the services it
// displaced. A service the running probe never sees (a container that does
// not follow the citadel-<name> convention, a native engine still loading
// before it serves) is reported, not failed: the probe cannot tell it from a
// crash. A service that keeps running without VRAM on the chosen card is
// reported loudly, not failed: engines that load weights lazily hold no VRAM
// until the first request. A cancelled context ends the check early as
// unconfirmed (a warning, not a failure): cancellation is not a crash.
func (t *gpuStartTx) confirm() error {
	if t == nil || t.done || t.adm.gpu < 0 || t.adm.needMB <= 0 {
		return nil
	}
	h := t.h
	deadline := h.gpuNow().Add(gpuSettleWindow)
	down, seen := 0, false
	for {
		if err := t.ctx.Context().Err(); err != nil {
			t.ctx.Log("warning", "     - [gpu] WARNING: placement check for %s on GPU %d cancelled (%v); not confirmed",
				t.svc.Name, t.adm.gpu, err)
			return nil
		}
		if !h.serviceRunning(t.svc) {
			if seen {
				down++
			}
			if down >= 2 {
				t.crashed = true
				return fmt.Errorf("%s exited within %s of starting on GPU %d (crash or out of memory while loading?)",
					t.svc.Name, gpuSettleWindow, t.adm.gpu)
			}
		} else {
			down, seen = 0, true
			if st, err := h.collectNodeStatusForAdmission(nil); err == nil {
				if onGPU, other := vramPlacement(st, t.svc.Name, t.adm.gpu); onGPU > 0 {
					t.ctx.Log("info", "     - [gpu] %s holds %d MB on GPU %d", t.svc.Name, onGPU, t.adm.gpu)
					return nil
				} else if other > 0 {
					t.ctx.Log("warning", "     - [gpu] WARNING: %s holds %d MB on another GPU, not on GPU %d that admission reserved", t.svc.Name, other, t.adm.gpu)
					return nil
				}
			}
		}
		if !h.gpuNow().Before(deadline) {
			if down > 0 {
				t.crashed = true
				return fmt.Errorf("%s is not running after start on GPU %d", t.svc.Name, t.adm.gpu)
			}
			if !seen {
				t.ctx.Log("warning", "     - [gpu] WARNING: could not confirm %s is running on GPU %d %s after start; check its logs",
					t.svc.Name, t.adm.gpu, gpuSettleWindow)
				return nil
			}
			t.ctx.Log("warning", "     - [gpu] WARNING: %s holds no VRAM on GPU %d %s after start; if it loads weights at startup it is running on the CPU (check its GPU flags and logs)",
				t.svc.Name, t.adm.gpu, gpuSettleWindow)
			return nil
		}
		h.gpuSleep(gpuTransitionPoll)
	}
}

// vramPlacement returns name's live VRAM on gpu and on every other GPU, from
// its footprint. A footprint without a per-GPU split counts as on gpu.
func vramPlacement(st *status.NodeStatus, name string, gpu int) (onGPU, other int) {
	for _, s := range st.Services {
		if s.Name != name || s.Footprint == nil {
			continue
		}
		if len(s.Footprint.VRAMMBByGPU) > 0 {
			for idx, mb := range s.Footprint.VRAMMBByGPU {
				if idx == gpu {
					onGPU += mb
				} else {
					other += mb
				}
			}
			continue
		}
		onGPU += int(s.Footprint.VRAMBytes / mib)
	}
	return onGPU, other
}

// commit ends a successful start: it clears the service's own preemption
// marker and its backoff, then releases the lock.
func (t *gpuStartTx) commit() {
	if t == nil || t.done {
		return
	}
	t.done = true
	defer t.release()
	if t.svc.PreemptedBy != "" {
		if err := t.h.setPreemptedMarkersInManifestFile(t.svc.Name, "", ""); err != nil {
			t.ctx.Log("warning", "     - could not clear preemption marker for %s: %v", t.svc.Name, err)
		}
	}
	if len(t.adm.preempted) > 0 {
		t.h.clearGPUBackoff(t.svc.Name)
	}
}

// abort ends a start that did not succeed. When the service is not running,
// the services admission stopped for it are restarted and the service enters
// restart backoff, so a start that keeps failing cannot stop and restart
// its victims on every reconcile pass. A service the placement check saw
// crash is stopped first (a restart policy may be bringing it back onto the
// card); if that stop cannot be verified, its victims stay down rather than
// start beside it. The cleanup runs even when the job's context was
// cancelled.
func (t *gpuStartTx) abort() {
	if t == nil || t.done {
		return
	}
	t.done = true
	defer t.release()
	if len(t.adm.preempted) == 0 {
		return
	}
	ctx := t.ctx
	ctx.Ctx = context.WithoutCancel(t.ctx.Context())
	if t.crashed {
		if err := t.h.stopFailedStart(ctx, t.svc); err != nil {
			until := t.h.recordGPUBackoff(t.svc.Name)
			t.ctx.Log("warning", "     - [gpu] could not stop %s after it failed on GPU %d: %v; %s stay down until it is stopped, and it will not preempt again before %s",
				t.svc.Name, t.adm.gpu, err, strings.Join(t.adm.preempted, ", "), until.Format(time.RFC3339))
			return
		}
		t.h.waitForServiceRelease(ctx, t.svc.Name)
	} else if t.h.serviceRunning(t.svc) {
		return
	}
	if err := t.h.RollbackPreemption(ctx, t.svc.Name, t.adm.preempted); err != nil {
		t.ctx.Log("warning", "     - [gpu] %v", err)
	}
	until := t.h.recordGPUBackoff(t.svc.Name)
	t.ctx.Log("warning", "     - [gpu] %s failed after preempting %s; it will not preempt again before %s",
		t.svc.Name, strings.Join(t.adm.preempted, ", "), until.Format(time.RFC3339))
}

// stopFailedStart stops a service whose start failed the placement check
// and verifies it is down. A container that crashed under a restart policy
// shows as restarting, not running, so the regular stop would skip it:
// compose down runs unconditionally first.
func (h *ServiceHandler) stopFailedStart(ctx JobContext, svc manifestService) error {
	if h.stopServiceFn != nil {
		return h.stopServiceFn(svc.Name)
	}
	if h.resolveKind(svc) == "docker" {
		if err := h.composeDown(svc); err != nil {
			return err
		}
	}
	if err := h.stopVictim(ctx, svc.Name); err != nil {
		return err
	}
	if h.serviceRunning(svc) {
		return fmt.Errorf("%s is still running after stop", svc.Name)
	}
	return nil
}

// GPUStart is an admitted start driven from outside the jobs package (boot,
// `citadel run`, the TUI, module start). A nil *GPUStart is valid: every
// method is a no-op.
type GPUStart struct {
	tx *gpuStartTx
	// staleMarker is set when admission left the start to the legacy path
	// but the service still carries a preemption marker: a successful start
	// clears it.
	h           *ServiceHandler
	staleMarker string
}

// BeginGPUStart runs admission for the named manifest service and holds the
// GPU transition lock until Finish. It returns a nil *GPUStart when the
// service does not go through GPU admission (no gpu block, no marker) or the
// node has no manifest.
func (h *ServiceHandler) BeginGPUStart(ctx JobContext, name string) (*GPUStart, error) {
	manifest, err := h.loadManifest()
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot start %s: load manifest for GPU admission: %w", name, err)
	}
	svc, ok := h.findService(manifest, name)
	if !ok {
		return nil, nil
	}
	tx, err := h.beginGPUStart(ctx, svc, 0)
	if err != nil {
		return nil, err
	}
	if tx == nil {
		if svc.PreemptedBy == "" {
			return nil, nil
		}
		return &GPUStart{h: h, staleMarker: svc.Name}, nil
	}
	return &GPUStart{tx: tx}, nil
}

// Preempted lists the services this start stopped.
func (s *GPUStart) Preempted() []string {
	if s == nil || s.tx == nil {
		return nil
	}
	return s.tx.adm.preempted
}

// Finish ends the start. With startErr nil it runs the placement check and
// commits; a failed check is returned as the start's error. Either way a
// failed start restores the services it displaced. Finish returns the error
// the caller should report.
func (s *GPUStart) Finish(startErr error) error {
	if s == nil {
		return startErr
	}
	if s.tx == nil {
		if startErr == nil && s.staleMarker != "" {
			_ = s.h.ClearPreemption(s.staleMarker)
		}
		return startErr
	}
	if startErr == nil {
		startErr = s.tx.confirm()
	}
	if startErr != nil {
		s.tx.abort()
		return startErr
	}
	s.tx.commit()
	return nil
}

// stopVictim stops a service admission preempted and verifies it is down: an
// adopted external engine or a host-managed native unit reports success
// while still running, and still holds its VRAM.
func (h *ServiceHandler) stopVictim(ctx JobContext, name string) error {
	if h.stopServiceFn != nil {
		return h.stopServiceFn(name)
	}
	manifest, err := h.loadManifest()
	if err != nil {
		return fmt.Errorf("failed to load manifest: %w", err)
	}
	svc, ok := h.findService(manifest, name)
	if !ok {
		return fmt.Errorf("service %q not found in manifest", name)
	}
	res, err := h.serviceStop(JobContext{LogFn: func(string, string) {}, Ctx: ctx.Ctx}, svc)
	if err != nil {
		return err
	}
	if !stopSucceeded(res) {
		var parsed serviceResult
		_ = json.Unmarshal(res, &parsed)
		msg := strings.TrimSpace(parsed.Error)
		if msg == "" {
			msg = strings.TrimSpace(parsed.Message)
		}
		if msg == "" {
			msg = "still running after stop"
		}
		return fmt.Errorf("%s did not stop: %s", name, msg)
	}
	return nil
}

// waitForGPURelease polls until the stopped victims' VRAM is back: a fresh
// plan for the request fits on its GPU without preempting anything more.
func (h *ServiceHandler) waitForGPURelease(ctx JobContext, manifest *serviceManifest, svc manifestService, need int) error {
	deadline := h.gpuNow().Add(gpuReleaseWait)
	for {
		st, err := h.collectNodeStatusForAdmission(manifest)
		if err != nil {
			return nil // no signal: the stops themselves succeeded
		}
		inventory := gpuInventoryFrom(st.GPU)
		plan := status.PlanGPUAdmission(inventory, gpuHoldersFrom(st, svc.Name, manifest, inventory), status.GPUAdmissionRequest{
			Name: svc.Name, VRAMMB: need, Priority: svc.GPU.PriorityOrDefault(),
		})
		if plan.Fits && len(plan.Preempt) == 0 {
			return nil
		}
		if !h.gpuNow().Before(deadline) || ctx.Context().Err() != nil {
			return fmt.Errorf("VRAM was not released within %s of stopping the preempted services: %s", gpuReleaseWait, plan.Reason)
		}
		h.gpuSleep(gpuTransitionPoll)
	}
}

// waitForServiceRelease polls until name no longer shows as running with
// VRAM, so a restore does not start before the stopped preemptor's memory
// is free. Gives up silently after gpuReleaseWait: restores still go through
// admission, which refuses when the card is still full.
func (h *ServiceHandler) waitForServiceRelease(ctx JobContext, name string) {
	deadline := h.gpuNow().Add(gpuReleaseWait)
	for {
		st, err := h.collectNodeStatusForAdmission(nil)
		if err != nil {
			return
		}
		holding := false
		for _, s := range st.Services {
			if s.Name == name && s.Status == status.ServiceStatusRunning && s.Footprint != nil && s.Footprint.VRAMBytes > 0 {
				holding = true
			}
		}
		if !holding || !h.gpuNow().Before(deadline) || ctx.Context().Err() != nil {
			return
		}
		h.gpuSleep(gpuTransitionPoll)
	}
}

// gpuBackoffEntry is one service's restart backoff after failed preempting
// starts. Kept in a side file, not the manifest, so no manifest struct has to
// model it.
type gpuBackoffEntry struct {
	Failures int       `json:"failures"`
	Until    time.Time `json:"until"`
}

func (h *ServiceHandler) gpuBackoffPath() string {
	return filepath.Join(gpuArbitrationDir(h.ConfigDir), "backoff.json")
}

func (h *ServiceHandler) loadGPUBackoff() map[string]gpuBackoffEntry {
	out := map[string]gpuBackoffEntry{}
	data, err := os.ReadFile(h.gpuBackoffPath())
	if err != nil {
		return out
	}
	_ = json.Unmarshal(data, &out)
	return out
}

func (h *ServiceHandler) saveGPUBackoff(m map[string]gpuBackoffEntry) {
	if err := os.MkdirAll(gpuArbitrationDir(h.ConfigDir), 0700); err != nil {
		return
	}
	data, err := json.Marshal(m)
	if err != nil {
		return
	}
	_ = os.WriteFile(h.gpuBackoffPath(), data, 0600)
}

// gpuBackoffUntil returns when name may preempt again; zero when it may now.
func (h *ServiceHandler) gpuBackoffUntil(name string) time.Time {
	e, ok := h.loadGPUBackoff()[name]
	if !ok || !h.gpuNow().Before(e.Until) {
		return time.Time{}
	}
	return e.Until
}

// recordGPUBackoff doubles name's backoff (from gpuBackoffBase up to
// gpuBackoffMax) and returns the time it ends.
func (h *ServiceHandler) recordGPUBackoff(name string) time.Time {
	m := h.loadGPUBackoff()
	e := m[name]
	e.Failures++
	d := gpuBackoffBase
	for i := 1; i < e.Failures && d < gpuBackoffMax; i++ {
		d *= 2
	}
	if d > gpuBackoffMax {
		d = gpuBackoffMax
	}
	e.Until = h.gpuNow().Add(d)
	m[name] = e
	h.saveGPUBackoff(m)
	return e.Until
}

func (h *ServiceHandler) clearGPUBackoff(name string) {
	m := h.loadGPUBackoff()
	if _, ok := m[name]; !ok {
		return
	}
	delete(m, name)
	h.saveGPUBackoff(m)
}

// sortVictimsForRestart orders services for a restart: highest priority
// first, then by name.
func sortVictimsForRestart(victims []manifestService) {
	sort.SliceStable(victims, func(i, j int) bool {
		pi, pj := victims[i].GPU.PriorityOrDefault(), victims[j].GPU.PriorityOrDefault()
		if pi != pj {
			return pi > pj
		}
		return victims[i].Name < victims[j].Name
	})
}
