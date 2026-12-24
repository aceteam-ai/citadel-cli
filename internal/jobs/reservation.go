// internal/jobs/reservation.go
package jobs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/finetunesafety"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	embeddedservices "github.com/aceteam-ai/citadel-cli/services"
)

// Package-level doc for the job-scoped GPU reservation primitive
// (citadel-cli#832). This EXTENDS #577's preemption (PlanPreemption / the
// pinned_services allowlist / the durable desired_status marker) rather than
// reimplementing it: Reserve reuses buildPreemptCandidates + PlanPreemption
// verbatim, and evicts through the exact same durable-stop path preemptForVRAM
// uses. The new piece is the auto-RESTORE leg: every service Reserve stops is
// additionally tagged evicted_by_job=<jobID> in citadel.yaml (see
// setEvictedMarkersInManifestFile), and Release(jobID) restarts exactly the
// services carrying that tag and clears it.
//
// Crash-safety is manifest-marker-driven, not in-process state, by design: a
// crashed or killed worker leaves the tag in place (the OS never rolls back a
// completed file write), and ReconcileOrphanedReservations restores everything
// still tagged. There is deliberately NO separate reservation record/ledger
// file — the per-service yaml tag IS the single source of truth, so there is
// nothing else that could drift out of sync with it.
//
// One-process-per-node precondition: "any evicted_by_job tag found at startup
// is orphaned" is only true because a citadel node runs (at most) one active
// job-consuming worker at a time. ReconcileOrphanedReservations therefore
// takes an explicit holdsWorkerLock bool instead of assuming its caller
// checked — see that function's doc for the exact contract. The control-center
// worker now holds the same lock while it consumes jobs, but reconcile is still
// wired only in `citadel work`; a future control-center reservation caller
// must decide how to restore orphaned tags on its own startup.
// A fine-tune safety hold additionally vetoes reconciliation even after a
// crashed worker releases that lock: its named trainer may still be running
// outside the worker process.

// Reservation is the result of a job-scoped GPU VRAM hold (citadel-cli#832).
type Reservation struct {
	// JobID is the caller-supplied identifier this reservation is scoped to.
	JobID string
	// RequiredVRAMBytes is the budget Reserve was asked to fit. Zero for a
	// Reservation returned by ReserveExclusive (aceteam#8248/#8249, see
	// model_exclusivity.go) — exclusive mode has no budget, it evicts
	// unconditionally.
	RequiredVRAMBytes uint64
	// Exclusive reports whether this Reservation was produced by
	// ReserveExclusive rather than Reserve: every non-pinned running
	// candidate was evicted unconditionally (no fit-check arithmetic), not
	// the minimal prefix that satisfies RequiredVRAMBytes.
	Exclusive bool
	// Evicted lists the non-pinned services this reservation durably stopped,
	// in eviction order (idle-first, then largest-VRAM-first for Reserve;
	// name-ascending for ReserveExclusive, which stops all of them so order
	// does not affect the outcome). Empty when the budget already fit without
	// eviction, when RequiredVRAMBytes==0, or (Exclusive) when nothing
	// non-pinned was running.
	Evicted []string
	// Reason is a human-readable explanation, mirroring status.PreemptPlan.Reason.
	Reason string
	// FreeVRAMBytes is the free VRAM this node reported AFTER eviction
	// completed (ReserveExclusive only — see docs/design-model-exclusivity.md
	// §2.1: exclusive mode reports the ACTUAL resulting free VRAM rather than
	// asking the caller to predict it from a precomputed budget). Zero/unset
	// for a plain Reserve.
	FreeVRAMBytes uint64
	// FreeVRAMKnown reports whether FreeVRAMBytes is a real reading (false
	// when the post-eviction status collection failed or no GPU reports a
	// memory total — the eviction itself still succeeded either way, this
	// only affects whether the caller can print a resulting-free-VRAM number).
	FreeVRAMKnown bool
}

// ReservationSummary is the read-only, heartbeat-facing view of an active
// reservation (citadel-cli#832), returned by ActiveReservations. Kept
// jobs-local (not internal/status) and mapped to status.GPUReservation by the
// caller (cmd/work.go's reservationsFrom), mirroring how citadel-cli#717
// keeps worker.SwapStats local and projects it via swapStatsFrom — see that
// pattern's doc in CLAUDE.md for why: internal/status cannot import
// internal/jobs (jobs already imports status).
type ReservationSummary struct {
	JobID           string
	EvictedServices []string
}

// WithHeldServiceGuard guards a local service start or a mutation that could
// erase a held reservation tag. A service tagged by the active fine-tune job
// must remain stopped and tagged until verified cleanup; unrelated services
// retain their existing behavior. The filesystem lock also prevents a
// fine-tune reservation from tagging the service mid-start. Remote
// SERVICE_START jobs use their existing Runner demand-yield path.
func (h *ServiceHandler) WithHeldServiceGuard(name string, start func() error) error {
	return h.withHeldServiceGuard(name, true, "", false, start)
}

// WithHeldServiceGuardIncoming includes the definition about to replace the
// on-disk compose. The caller must perform every write and start inside fn;
// checking only the old file would admit a CPU-to-GPU update under a hold.
func (h *ServiceHandler) WithHeldServiceGuardIncoming(name, incomingComposePath string, incomingRequiresGPU bool, fn func() error) error {
	return h.withHeldServiceGuard(name, true, incomingComposePath, incomingRequiresGPU, fn)
}

// A stop may still proceed for an untagged serving module; it only needs to
// preserve a tag it would otherwise erase. Start operations additionally
// block any GPU/model-serving service even when it was already stopped and
// therefore had no eviction tag.
func (h *ServiceHandler) withHeldServiceGuard(name string, blockGPUDemand bool, incomingComposePath string, incomingRequiresGPU bool, mutation func() error) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("local service start: name is required")
	}
	return finetunesafety.WithExclusive(finetunesafety.Dir(h.ConfigDir), func() error {
		holdJob, held, err := finetunesafety.HeldJobID(h.ConfigDir)
		if err != nil {
			return fmt.Errorf("local service start %s: %w", name, err)
		}
		if held {
			manifest, err := h.loadManifest()
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("local service start %s: cannot inspect held reservation: %w", name, err)
				}
				manifest = &serviceManifest{}
			}
			for _, service := range manifest.Services {
				if service.Name == name && service.EvictedByJob == holdJob {
					return fmt.Errorf("local service start %s: service is reserved by active fine-tune job; verified cleanup required", name)
				}
			}
			if blockGPUDemand {
				if incomingRequiresGPU {
					return fmt.Errorf("local service start %s: incoming service is reserved by active fine-tune job; verified cleanup required", name)
				}
				incomingKnown := incomingComposePath != ""
				if incomingKnown {
					contents, readErr := os.ReadFile(incomingComposePath)
					if readErr != nil {
						return fmt.Errorf("local service start %s: cannot inspect incoming compose: %w", name, readErr)
					}
					incomingGPU, parseErr := catalog.ComposeDeclaresGPU(string(contents))
					if parseErr != nil {
						return fmt.Errorf("local service start %s: cannot parse incoming compose: %w", name, parseErr)
					}
					if incomingGPU {
						return fmt.Errorf("local service start %s: incoming service is reserved by active fine-tune job; verified cleanup required", name)
					}
				}
				gpu, inspectErr := h.serviceMayDemandGPU(name, manifest, incomingKnown)
				if inspectErr != nil {
					return fmt.Errorf("local service start %s: cannot prove service is non-GPU while fine-tune is active: %w", name, inspectErr)
				}
				if gpu {
					return fmt.Errorf("local service start %s: service is reserved by active fine-tune job; verified cleanup required", name)
				}
			}
		}
		return mutation()
	})
}

// serviceMayDemandGPU classifies NEW starts, not just services fine-tune would
// evict. A previously stopped serving engine is untagged, yet starting it
// during training would still overlap the trainer. Check the canonical engine
// budget and both embedded/on-disk compose GPU declarations. Catalog requires
// metadata catches catalog-only modules. Unknown custom services with no
// inspectable compose or catalog metadata fail closed under an active hold.
func (h *ServiceHandler) serviceMayDemandGPU(name string, manifest *serviceManifest, incomingKnown bool) (bool, error) {
	if finetunesafety.CouldEvict(name) || status.EngineVRAMEstimateMB(name) > 0 {
		return true, nil
	}
	inspected := false
	if embedded, ok := embeddedservices.ServiceMap[name]; ok {
		gpu, err := catalog.ComposeDeclaresGPU(embedded)
		if err != nil {
			return false, fmt.Errorf("embedded compose: %w", err)
		}
		inspected = true
		if gpu {
			return true, nil
		}
	}
	for _, service := range manifest.Services {
		if service.Name != name || service.ComposeFile == "" {
			continue
		}
		path := service.ComposeFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(h.ConfigDir, path)
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return false, fmt.Errorf("read compose %s: %w", path, err)
		}
		gpu, err := catalog.ComposeDeclaresGPU(string(contents))
		if err != nil {
			return false, fmt.Errorf("parse compose %s: %w", path, err)
		}
		inspected = true
		if gpu {
			return true, nil
		}
		break
	}
	definition, err := catalog.LoadServiceManifest(name)
	if err == nil {
		inspected = true
		if definition.Requires.GPU || definition.Requires.VRAMMinGB > 0 {
			return true, nil
		}
	} else if !errors.Is(err, catalog.ErrServiceNotFound) {
		return false, fmt.Errorf("inspect catalog metadata: %w", err)
	}
	if !inspected && !incomingKnown {
		return false, fmt.Errorf("no inspectable GPU declaration for %q", name)
	}
	return false, nil
}

// Reserve evicts non-pinned services to free requiredVRAMBytes of VRAM on
// behalf of jobID, durably tagging every service it stops with
// evicted_by_job=jobID so Release(jobID) (or a crash-recovery reconcile) can
// restore exactly this reservation's evictions later. It reuses #577's
// decision unchanged: buildPreemptCandidates (idle-first, largest-VRAM-first
// ordering) feeding status.PlanPreemption.
//
// jobID must be non-empty (it is both the tag value and the Release/reconcile
// lookup key). requiredVRAMBytes==0 is a valid no-op reservation (nothing to
// enforce, mirrors PlanPreemption's own contract) — it still returns a
// Reservation, just with an empty Evicted list, so a caller can always treat
// Reserve's return the same way regardless of budget.
//
// Deliberate divergence from preemptForVRAM (#577): preemptForVRAM SKIPS the
// VRAM fit check (logs and returns nil) when free VRAM cannot be determined —
// safe there because a SERVICE_START with no confirmed fit signal simply
// proceeds un-preempted. Reserve is a caller's explicit ask for a GUARANTEED
// hold, so an unknown free-VRAM signal is instead a hard error: silently
// granting a reservation with no fit evidence would defeat the point of
// reserving at all.
//
// On failure to fit (the budget cannot be met without evicting a pinned
// service), Reserve rejects the reservation: it returns a nil error only on
// success. On a MID-PLAN eviction failure (a stop call itself errors), Reserve
// still returns a valid, non-nil *Reservation reflecting exactly what it
// managed to evict (already durably tagged+stopped) alongside a non-nil error
// — the reservation is real and partially in effect, so the caller MUST still
// call Release(jobID) to clean it up (or leave it for a crash-recovery
// reconcile, which will restore it exactly as if the process had died).
func (h *ServiceHandler) Reserve(ctx JobContext, jobID string, requiredVRAMBytes uint64) (*Reservation, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, fmt.Errorf("reserve: job id is required")
	}

	res := &Reservation{JobID: jobID, RequiredVRAMBytes: requiredVRAMBytes}
	if requiredVRAMBytes == 0 {
		res.Reason = "no VRAM requirement declared; nothing reserved"
		return res, nil
	}

	st, err := h.collectNodeStatus()
	if err != nil {
		return nil, fmt.Errorf("reserve %s: could not collect node status: %w", jobID, err)
	}
	freeVRAM, ok := freeVRAMBytes(st.GPU)
	if !ok {
		return nil, fmt.Errorf("reserve %s: GPU free VRAM unknown on this node; refusing to grant an unverifiable reservation", jobID)
	}

	manifest, err := h.loadManifest()
	if err != nil {
		return nil, fmt.Errorf("reserve %s: failed to load manifest: %w", jobID, err)
	}
	pinned := manifest.pinnedSet()
	allowlistedUnits := externalUnitAllowlist(manifest)

	// No exclusion: unlike preemptForVRAM (which excludes the deploy target
	// itself), a reservation is not necessarily a manifest service — it is a
	// job-scoped VRAM hold. "" never matches a real service name.
	candidates := buildPreemptCandidates(st, "", pinned)
	// External engines contribute their live VRAM only to reservations, and only
	// when the node explicitly allowlisted the exact host unit. Non-allowlisted
	// units stay out of the plan; remember them so a budget that can only be met
	// by touching one fails with an explicit refusal instead of silently not
	// fitting (or, worse, being stopped).
	externals := make(map[string]externalUnitCandidate)
	blockedUnits := make(map[string]bool)
	for i := range st.Services {
		svc := &st.Services[i]
		unit := strings.TrimSpace(svc.ExternalUnit)
		if unit == "" || svc.Status != status.ServiceStatusRunning || pinned[svc.Name] {
			continue
		}
		var vram uint64
		if svc.Footprint != nil {
			vram = svc.Footprint.VRAMBytes
		}
		if !allowlistedUnits[unit] {
			if vram > 0 {
				blockedUnits[unit] = true
			}
			continue
		}
		externals[svc.Name] = externalUnitCandidate{
			Unit:   unit,
			Models: append([]string(nil), svc.Models...),
		}
		candidates = append(candidates, status.PreemptCandidate{
			Name:      svc.Name,
			VRAMBytes: vram,
			Idle:      !status.FootprintActive(svc.Footprint),
		})
	}
	plan := status.PlanPreemption(candidates, requiredVRAMBytes, freeVRAM)
	res.Reason = plan.Reason
	if !plan.Fits {
		if len(blockedUnits) > 0 {
			blocked := make([]string, 0, len(blockedUnits))
			for unit := range blockedUnits {
				blocked = append(blocked, unit)
			}
			sort.Strings(blocked)
			return nil, fmt.Errorf("cannot reserve for job %s: external systemd unit(s) %s hold VRAM but are not listed in evictable_external_units; refusing to stop a host unit citadel is not allowed to manage (%s)", jobID, strings.Join(blocked, ", "), plan.Reason)
		}
		return nil, fmt.Errorf("cannot reserve for job %s: %s", jobID, plan.Reason)
	}
	if len(plan.Stop) == 0 {
		return res, nil // already fits; no eviction needed
	}
	until := reservationUntil(ctx)

	// Look up each candidate's CURRENT desired_status so Release can restore
	// that exact prior durable intent rather than unconditionally clearing it
	// (see EvictedPriorStatus's doc).
	priorStatus := make(map[string]string, len(manifest.Services))
	for _, s := range manifest.Services {
		priorStatus[s.Name] = s.DesiredStatus
	}

	ctx.Log("info", "     - [reserve %s] %s", jobID, plan.Reason)
	for _, name := range plan.Stop {
		// Durable FIRST (mirrors preemptForVRAM's "durable FIRST" pattern): tag
		// with the job id and the prior status, THEN stop. If the process dies
		// between the tag write and the stop call, the tag alone is enough for
		// ReconcileOrphanedReservations to notice and self-heal (a start on an
		// already-running service is a harmless no-op).
		if ext, ok := externals[name]; ok {
			if err := h.setExternalUnitEvictionMarkersInManifestFile(ext.Unit, jobID, ext.Models, until); err != nil {
				return res, fmt.Errorf("reserve %s: could not tag external unit %s as evicted: %w", jobID, ext.Unit, err)
			}
			if err := runExternalUnitAction(ctx, "stop", ext.Unit); err != nil {
				return res, fmt.Errorf("reserve %s: failed to evict external unit %s: %w", jobID, ext.Unit, err)
			}
			res.Evicted = append(res.Evicted, ext.Unit)
			ctx.Log("info", "     - [reserve %s] evicted external unit %s to free VRAM", jobID, ext.Unit)
			continue
		}
		if err := h.setServiceHoldMarkersInManifestFile(name, jobID, priorStatus[name], modelsForService(st, name), until); err != nil {
			return res, fmt.Errorf("reserve %s: could not tag %s as evicted: %w", jobID, name, err)
		}
		if err := h.setDesiredStatusInManifestFile(name, "stopped"); err != nil {
			ctx.Log("warning", "     - [reserve %s] could not mark %s stopped: %v", jobID, name, err)
		}
		if err := h.stopByName(name); err != nil {
			return res, fmt.Errorf("reserve %s: failed to evict %s: %w", jobID, name, err)
		}
		res.Evicted = append(res.Evicted, name)
		ctx.Log("info", "     - [reserve %s] evicted %s to free VRAM", jobID, name)
	}
	return res, nil
}

// ReserveNamed durably stops only the named, running services for a job. Fine
// tuning uses this instead of whole-card exclusivity: the approved window
// permits stopping unlimited-ocr and ollama, while paw-compile may keep serving.
// A partial reservation is returned with an error and must still be released.
func (h *ServiceHandler) ReserveNamed(ctx JobContext, jobID string, names []string) (*Reservation, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, fmt.Errorf("reserve named: job id is required")
	}
	res := &Reservation{JobID: jobID}
	st, err := h.collectNodeStatus()
	if err != nil {
		return nil, fmt.Errorf("reserve named %s: collect status: %w", jobID, err)
	}
	manifest, err := h.loadManifest()
	if err != nil {
		return nil, fmt.Errorf("reserve named %s: load manifest: %w", jobID, err)
	}
	wanted := make(map[string]bool, len(names))
	for _, name := range names {
		wanted[name] = true
	}
	prior := make(map[string]string, len(manifest.Services))
	for _, svc := range manifest.Services {
		prior[svc.Name] = svc.DesiredStatus
	}
	var stop []string
	for _, candidate := range buildPreemptCandidates(st, "", manifest.pinnedSet()) {
		if !wanted[candidate.Name] {
			continue
		}
		if candidate.Pinned {
			return res, fmt.Errorf("reserve named %s: required service %s is pinned", jobID, candidate.Name)
		}
		stop = append(stop, candidate.Name)
	}
	sort.Strings(stop)
	for _, name := range stop {
		if err := h.setEvictedMarkersInManifestFile(name, jobID, prior[name]); err != nil {
			return res, fmt.Errorf("reserve named %s: tag %s: %w", jobID, name, err)
		}
		if err := h.setDesiredStatusInManifestFile(name, "stopped"); err != nil {
			return res, fmt.Errorf("reserve named %s: mark %s stopped: %w", jobID, name, err)
		}
		if err := h.stopByName(name); err != nil {
			return res, fmt.Errorf("reserve named %s: stop %s: %w", jobID, name, err)
		}
		res.Evicted = append(res.Evicted, name)
		ctx.Log("info", "     - [reserve %s] stopped %s for fine tuning", jobID, name)
	}
	return res, nil
}

// Release restores every service tagged evicted_by_job==jobID: restarts each
// one, then restores EvictedPriorStatus (rather than unconditionally clearing
// desired_status — see that field's doc), THEN clears the reservation tag —
// in that order, deliberately (see the inline comment at the call site for
// why the order is load-bearing, not cosmetic). A service is appended to the
// returned slice, and its tag cleared, only when EVERY step succeeds; a
// failure at any step (start, desired_status restore, or tag clear) KEEPS its
// tag and is folded into a non-nil returned error — Release never reports
// success while leaving inconsistent on-disk state. A still-tagged service is
// picked up again by a retried Release (or a later crash-recovery reconcile)
// — this is what makes Release safe to call more than once.
//
// Idempotent: when no service carries jobID's tag (nothing ever evicted, or a
// prior Release/reconcile already restored everything), Release is a no-op:
// it returns an empty slice and a nil error.
//
// Tag-scoped by construction: Release only ever acts on services whose
// CURRENT evicted_by_job tag equals jobID, so it can never restart a service
// an operator independently stopped for another reason — an explicit
// SERVICE_STOP/SERVICE_START clears the tag (see Execute()), which is exactly
// what makes that service invisible to every future Release call.
// An active fine-tune safety hold blocks this generic API, even when jobID
// names another tag. Only the fine-tune worker's verified-termination cleanup
// API may restore its matching tag while the hold remains.
func (h *ServiceHandler) Release(ctx JobContext, jobID string) ([]string, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, fmt.Errorf("release: job id is required")
	}
	var restored []string
	err := finetunesafety.WithExclusive(finetunesafety.Dir(h.ConfigDir), func() error {
		if err := finetunesafety.RequireAbsent(h.ConfigDir); err != nil {
			return err
		}
		var releaseErr error
		restored, releaseErr = h.releaseReservation(ctx, jobID)
		return releaseErr
	})
	if err != nil {
		return restored, fmt.Errorf("release %s: %w", jobID, err)
	}
	return restored, nil
}

// ReleaseAfterVerifiedFineTuneTermination is only for the fine-tune worker
// after its named training container has been confirmed absent (or before a
// container was ever launched). It permits restoring THIS job's reservation
// while its durable hold still protects the node from generic/manual release.
// The worker clears the hold only after canonical terminal persistence.
func (h *ServiceHandler) ReleaseAfterVerifiedFineTuneTermination(ctx JobContext, jobID string) ([]string, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, fmt.Errorf("fine-tune release: job id is required")
	}
	var restored []string
	err := finetunesafety.WithExclusive(finetunesafety.Dir(h.ConfigDir), func() error {
		if err := finetunesafety.RequireOwned(h.ConfigDir, jobID); err != nil {
			return err
		}
		var releaseErr error
		restored, releaseErr = h.releaseReservation(ctx, jobID)
		return releaseErr
	})
	if err != nil {
		return restored, fmt.Errorf("fine-tune release %s: %w", jobID, err)
	}
	return restored, nil
}

func (h *ServiceHandler) releaseReservation(ctx JobContext, jobID string) ([]string, error) {
	manifest, err := h.loadManifest()
	if err != nil {
		return nil, fmt.Errorf("release %s: failed to load manifest: %w", jobID, err)
	}

	var restored []string
	var errs []string
	for _, s := range manifest.Services {
		if s.EvictedByJob != jobID {
			continue
		}
		name := s.Name
		if err := h.startByName(name); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", name, err))
			ctx.Log("warning", "     - [release %s] failed to restore %s: %v", jobID, name, err)
			continue // leave the tag in place so a retry/reconcile can pick it up
		}
		// Durable-FIRST, mirroring Reserve's "tag before stop" discipline in
		// reverse: restore the prior desired_status BEFORE clearing the
		// evicted_by_job/evicted_prior_status tag, and fold EITHER write's
		// failure into errs (never just logged) so Release cannot report
		// success while leaving inconsistent on-disk state.
		//
		// This order matters because the two writes are not symmetric: if
		// desired_status is restored first and the tag-clear then fails, the
		// tag is still present describing a fully-consistent, RECOVERABLE
		// state (desired_status already correct, service running) — a retried
		// Release or a crash-recovery reconcile revisits it and finishes the
		// job (both remaining writes are idempotent). The inverse order
		// (clear the tag first, as an earlier version of this function did)
		// risks the OPPOSITE, UNRECOVERABLE state on the same kind of
		// mid-write failure (disk full, I/O error, process killed here): tag
		// gone — so nothing (not a retry, not reconcile, which keys on the
		// tag) ever revisits this service again — while desired_status still
		// reads "stopped", silently stranding a running-but-marked-stopped
		// service off forever on the next boot (serviceStartDisabled skips
		// it). A service is only appended to restored once BOTH writes
		// succeed; otherwise it stays tagged and is deliberately excluded so
		// callers can rely on "not in restored ⇒ still tagged ⇒ will be
		// retried" as the invariant.
		if err := h.setDesiredStatusInManifestFile(name, s.EvictedPriorStatus); err != nil {
			errs = append(errs, fmt.Sprintf("%s: could not restore desired_status: %v", name, err))
			ctx.Log("warning", "     - [release %s] restored %s but could not restore prior desired_status: %v", jobID, name, err)
			continue
		}
		if err := h.setEvictedMarkersInManifestFile(name, "", ""); err != nil {
			errs = append(errs, fmt.Sprintf("%s: could not clear reservation tag: %v", name, err))
			ctx.Log("warning", "     - [release %s] restored %s but could not clear reservation tag: %v", jobID, name, err)
			continue
		}
		restored = append(restored, name)
		ctx.Log("info", "     - [release %s] restored %s", jobID, name)
	}
	// External host units carry the same durable hold in their own manifest
	// entry. Start the unit, then clear its markers; a failed start keeps the
	// tag so a retried Release or startup reconcile can finish the restore.
	for _, ext := range manifest.EvictableExternalUnits {
		if ext.EvictedByJob != jobID {
			continue
		}
		unit := strings.TrimSpace(ext.Unit)
		if unit == "" {
			continue
		}
		if err := runExternalUnitAction(ctx, "start", unit); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", unit, err))
			ctx.Log("warning", "     - [release %s] failed to restore external unit %s: %v", jobID, unit, err)
			continue
		}
		if err := h.setExternalUnitEvictionMarkersInManifestFile(unit, "", nil, ""); err != nil {
			errs = append(errs, fmt.Sprintf("%s: could not clear reservation tag: %v", unit, err))
			ctx.Log("warning", "     - [release %s] restarted %s but could not clear reservation tag: %v", jobID, unit, err)
			continue
		}
		restored = append(restored, unit)
		ctx.Log("info", "     - [release %s] restored external unit %s", jobID, unit)
	}
	if len(errs) > 0 {
		return restored, fmt.Errorf("release %s: failed to restore: %s", jobID, strings.Join(errs, "; "))
	}
	return restored, nil
}

// ReconcileOrphanedReservations restores every service still carrying a
// non-empty evicted_by_job tag at the moment it is called, grouped and
// restored per job id via Release.
//
// holdsWorkerLock is a REQUIRED, explicit assertion from the caller — not a
// convenience default — that this process currently holds
// internal/worklock's single-instance lock for this node. That is the ONLY
// thing that makes "any tag found here is orphaned" true: this ServiceHandler
// has created no reservations of its own yet (Reserve only ever runs from job
// dispatch, which starts after this call), so if exactly one worker can ever
// be live for a node, every tag found here was necessarily written by a
// PREVIOUS process invocation that exited (crashed, was killed, or was
// restarted) before calling Release for it — there is no live job anywhere
// else to wait for. The only correct call site today is cmd/work.go's
// runWork, immediately after a successful worklock.Acquire, before the job
// consume loop starts.
//
// The control-center TUI's owned worker now acquires the SAME worklock before
// consuming jobs; monitor-only mode does not consume. A later `citadel work`
// cannot acquire and reconcile while that control-center worker is live. The
// remaining asymmetry is startup restoration: only `citadel work` calls this
// function today. A future Reserve/Release caller in the control-center worker
// must decide whether and when to call it after taking the lock, before jobs
// can create new reservations. Local CLI/MCP reservation calls do not hold this
// worker lock and remain a separate ownership consideration.
// A previous worker's fine-tune container can outlive its process and lock, so
// an active fine-tune safety hold independently vetoes ALL reconciliation
// before any tag is released or service restarted. Only verified trainer
// termination, reservation restore, and canonical status persistence can
// remove that hold; startup must never infer cleanup from a stale lock or an
// absent worker.
//
// Idempotent: a service already restored (tag cleared) is not visited again,
// so calling this twice restores nothing the second time — see Release.
func (h *ServiceHandler) ReconcileOrphanedReservations(ctx JobContext, holdsWorkerLock bool) ([]string, error) {
	if !holdsWorkerLock {
		return nil, fmt.Errorf("reconcile reservations: refusing to run without the node's single-instance worker lock (internal/worklock) -- see cmd/work.go's runWork for the only safe call site")
	}
	// Check before reading or acting on ANY job tag. A hold can survive a worker
	// crash while the trainer container remains alive, so even other tagged jobs
	// must wait for explicit recovery rather than risk a GPU service restart.
	if err := finetunesafety.RequireAbsent(h.ConfigDir); err != nil {
		return nil, fmt.Errorf("reconcile reservations: %w", err)
	}

	manifest, err := h.loadManifest()
	if err != nil {
		return nil, fmt.Errorf("reconcile reservations: failed to load manifest: %w", err)
	}
	jobIDs := map[string]bool{}
	for _, s := range manifest.Services {
		if s.EvictedByJob != "" {
			jobIDs[s.EvictedByJob] = true
		}
	}
	for _, ext := range manifest.EvictableExternalUnits {
		if ext.EvictedByJob != "" {
			jobIDs[ext.EvictedByJob] = true
		}
	}
	if len(jobIDs) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(jobIDs))
	for id := range jobIDs {
		ids = append(ids, id)
	}
	sort.Strings(ids) // deterministic order for logs/tests

	var restored []string
	var errs []string
	for _, id := range ids {
		ctx.Log("info", "     - [reservation reconcile] found orphaned reservation %s from a previous run; restoring", id)
		r, err := h.Release(ctx, id)
		restored = append(restored, r...)
		if err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return restored, fmt.Errorf("reconcile reservations: %s", strings.Join(errs, "; "))
	}
	return restored, nil
}

// ActiveReservations returns the currently-active job-scoped GPU reservations
// (citadel-cli#832), derived from the evicted_by_job tags in citadel.yaml and
// grouped by job id. Pure read (one manifest parse), safe to call on every
// heartbeat tick — see cmd/work.go's reservationsFn / reservationsFrom for how
// this is surfaced on NodeStatus.GPUReservations.
func (h *ServiceHandler) ActiveReservations() ([]ReservationSummary, error) {
	manifest, err := h.loadManifest()
	if err != nil {
		return nil, err
	}
	byJob := map[string][]string{}
	var order []string
	for _, s := range manifest.Services {
		if s.EvictedByJob == "" {
			continue
		}
		if _, seen := byJob[s.EvictedByJob]; !seen {
			order = append(order, s.EvictedByJob)
		}
		byJob[s.EvictedByJob] = append(byJob[s.EvictedByJob], s.Name)
	}
	for _, ext := range manifest.EvictableExternalUnits {
		if ext.EvictedByJob == "" {
			continue
		}
		if _, seen := byJob[ext.EvictedByJob]; !seen {
			order = append(order, ext.EvictedByJob)
		}
		byJob[ext.EvictedByJob] = append(byJob[ext.EvictedByJob], ext.Unit)
	}
	sort.Strings(order)
	out := make([]ReservationSummary, 0, len(order))
	for _, id := range order {
		names := byJob[id]
		sort.Strings(names)
		out = append(out, ReservationSummary{JobID: id, EvictedServices: names})
	}
	return out, nil
}
