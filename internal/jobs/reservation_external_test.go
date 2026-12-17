package jobs

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/status"
)

const externalReservationManifestYAML = `node:
  name: test-node
services: []
evictable_external_units:
  - unit: ollama.service
`

const externalReservationNoAllowlistManifestYAML = `node:
  name: test-node
services: []
`

type fakeExternalUnitExec struct {
	mu       sync.Mutex
	actions  []string
	fail     map[string]bool
	onAction func(action, unit string)
}

func (f *fakeExternalUnitExec) run(_ JobContext, action, unit string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actions = append(f.actions, action+" "+unit)
	if f.onAction != nil {
		f.onAction(action, unit)
	}
	if f.fail[action+" "+unit] {
		return fmt.Errorf("simulated systemctl %s failure", action)
	}
	return nil
}

func withFakeExternalUnitExec(t *testing.T) *fakeExternalUnitExec {
	t.Helper()
	exec := &fakeExternalUnitExec{fail: map[string]bool{}}
	prev := externalUnitAction
	externalUnitAction = exec.run
	t.Cleanup(func() { externalUnitAction = prev })
	return exec
}

func externalServiceInfo(name, unit string, models []string, idle bool, vramGB float64) status.ServiceInfo {
	info := svcInfo(name, idle, vramGB)
	info.ExternalUnit = unit
	info.Models = models
	return info
}

func externalManifestEntry(t *testing.T, m map[string]interface{}, unit string) map[string]interface{} {
	t.Helper()
	entries, _ := m["evictable_external_units"].([]interface{})
	for _, raw := range entries {
		entry, _ := raw.(map[string]interface{})
		if entry != nil && entry["unit"] == unit {
			return entry
		}
	}
	return nil
}

// TestReserveIncludesAllowlistedExternalUnitAndReleaseRestoresIt pins the
// follow-up to #832: a host-managed engine reported as an external unit is a
// normal VRAM preemption candidate, but it is evicted with systemctl (never the
// container/native stop path) and restored on Release only when its unit is in
// the node's explicit evictable_external_units allowlist.
func TestReserveIncludesAllowlistedExternalUnitAndReleaseRestoresIt(t *testing.T) {
	exec := withFakeExternalUnitExec(t)
	st := fullGPUStatus(externalServiceInfo("ollama", "ollama.service", []string{"llama3"}, true, 10))
	h, local := newReservationTestHandlerWithManifest(t, externalReservationManifestYAML, st)
	// The durable tag must exist BEFORE systemctl stop: if the process dies
	// between the two, startup reconcile still knows to restore the unit.
	exec.onAction = func(action, unit string) {
		if action != "stop" {
			return
		}
		entry := externalManifestEntry(t, readManifestMap(t, h.ConfigDir), unit)
		if entry == nil || entry["evicted_by_job"] != testJobID {
			t.Errorf("tag missing at systemctl stop time: %v", entry)
		}
	}

	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	ctx := testCtx()
	deadlineCtx, cancel := context.WithDeadline(context.Background(), until)
	defer cancel()
	ctx.Ctx = deadlineCtx
	res, err := h.Reserve(ctx, testJobID, 6*1024*1024*1024)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if !equalStrings(res.Evicted, []string{"ollama.service"}) {
		t.Fatalf("Reservation.Evicted = %v, want [ollama.service]", res.Evicted)
	}
	if len(local.stopped) != 0 {
		t.Fatalf("local stop path used for external unit: %v", local.stopped)
	}
	if !equalStrings(exec.actions, []string{"stop ollama.service"}) {
		t.Fatalf("systemctl actions = %v, want [stop ollama.service]", exec.actions)
	}

	entry := externalManifestEntry(t, readManifestMap(t, h.ConfigDir), "ollama.service")
	if entry == nil {
		t.Fatal("external unit entry disappeared from manifest")
	}
	if entry["evicted_by_job"] != testJobID {
		t.Errorf("evicted_by_job = %v, want %s", entry["evicted_by_job"], testJobID)
	}
	if entry["evicted_until"] != until.Format(time.RFC3339) {
		t.Errorf("evicted_until = %v, want %s", entry["evicted_until"], until.Format(time.RFC3339))
	}
	models, _ := entry["evicted_models"].([]interface{})
	if len(models) != 1 || models[0] != "llama3" {
		t.Errorf("evicted_models = %v, want [llama3]", entry["evicted_models"])
	}

	restored, err := h.Release(testCtx(), testJobID)
	if err != nil {
		t.Fatalf("Release: %v", err)
	}
	if !equalStrings(restored, []string{"ollama.service"}) {
		t.Fatalf("Release restored %v, want [ollama.service]", restored)
	}
	if !equalStrings(exec.actions, []string{"stop ollama.service", "start ollama.service"}) {
		t.Fatalf("systemctl actions = %v, want stop then start ollama.service", exec.actions)
	}
	if len(local.started) != 0 {
		t.Fatalf("local start path used for external unit: %v", local.started)
	}
	entry = externalManifestEntry(t, readManifestMap(t, h.ConfigDir), "ollama.service")
	if entry == nil {
		t.Fatal("external unit entry disappeared from manifest after Release")
	}
	for _, key := range []string{"evicted_by_job", "evicted_until", "evicted_models"} {
		if _, present := entry[key]; present {
			t.Errorf("external unit still has %s after Release: %v", key, entry[key])
		}
	}
}

// TestReserveRejectsNonAllowlistedExternalUnitWithoutTouchingIt is the safety
// half of the same contract: a host unit absent from the allowlist is never a
// candidate, and when it is the only holder that could satisfy the budget the
// reservation fails with an explicit allowlist error rather than stopping it.
func TestReserveRejectsNonAllowlistedExternalUnitWithoutTouchingIt(t *testing.T) {
	exec := withFakeExternalUnitExec(t)
	st := fullGPUStatus(externalServiceInfo("ollama", "ollama.service", []string{"llama3"}, true, 10))
	h, local := newReservationTestHandlerWithManifest(t, externalReservationNoAllowlistManifestYAML, st)

	res, err := h.Reserve(testCtx(), testJobID, 6*1024*1024*1024)
	if err == nil {
		t.Fatalf("Reserve succeeded (res=%+v), want explicit allowlist refusal", res)
	}
	if !strings.Contains(err.Error(), "evictable_external_units") || !strings.Contains(err.Error(), "ollama.service") {
		t.Fatalf("Reserve error = %q, want it to name the allowlist and ollama.service", err)
	}
	if len(exec.actions) != 0 {
		t.Fatalf("non-allowlisted external unit was touched: %v", exec.actions)
	}
	if len(local.stopped) != 0 {
		t.Fatalf("non-allowlisted external unit reached the local stop path: %v", local.stopped)
	}
	entry := externalManifestEntry(t, readManifestMap(t, h.ConfigDir), "ollama.service")
	if entry != nil {
		t.Fatalf("manifest gained an external unit entry despite refusal: %v", entry)
	}
}

// TestReconcileRestoresOrphanedExternalUnit covers the crash path: the durable
// marker lives in the manifest, so the next worker startup can start the host
// unit again and clear the marker without any in-process reservation state.
func TestReconcileRestoresOrphanedExternalUnit(t *testing.T) {
	exec := withFakeExternalUnitExec(t)
	const orphaned = `node:
  name: test-node
services: []
evictable_external_units:
  - unit: ollama.service
    evicted_by_job: crashed-job
    evicted_models:
      - llama3
    evicted_until: 2030-01-02T03:04:05Z
`
	h, local := newReservationTestHandlerWithManifest(t, orphaned, fullGPUStatus())
	restored, err := h.ReconcileOrphanedReservations(testCtx(), true)
	if err != nil {
		t.Fatalf("ReconcileOrphanedReservations: %v", err)
	}
	if !equalStrings(restored, []string{"ollama.service"}) {
		t.Fatalf("reconcile restored %v, want [ollama.service]", restored)
	}
	if !equalStrings(exec.actions, []string{"start ollama.service"}) {
		t.Fatalf("systemctl actions = %v, want [start ollama.service]", exec.actions)
	}
	if len(local.started) != 0 {
		t.Fatalf("local start path used for external unit: %v", local.started)
	}
	entry := externalManifestEntry(t, readManifestMap(t, h.ConfigDir), "ollama.service")
	if entry == nil {
		t.Fatal("external unit entry disappeared from manifest")
	}
	if _, present := entry["evicted_by_job"]; present {
		t.Errorf("orphaned external unit still tagged after reconcile: %v", entry)
	}
}

// TestReserveDoesNotEvictAllowlistedUnitOnAmbiguousExternalEvidence covers the
// downstream half of the multi-owner rule: status marks such an engine External
// with no ExternalUnit (services.ExternalServiceProcesses refuses to pick one of
// several owning units). That evidence must never stop an allowlisted unit nor
// count its footprint as a generic managed candidate.
func TestReserveDoesNotEvictAllowlistedUnitOnAmbiguousExternalEvidence(t *testing.T) {
	exec := withFakeExternalUnitExec(t)
	info := svcInfo("ollama", true, 10)
	info.External = true // multiple owning units: no single ExternalUnit
	st := fullGPUStatus(info)
	h, local := newReservationTestHandlerWithManifest(t, externalReservationManifestYAML, st)

	res, err := h.Reserve(testCtx(), testJobID, 6*1024*1024*1024)
	if err == nil {
		t.Fatalf("Reserve succeeded (res=%+v), want failure: the only VRAM holder has no attributable unit", res)
	}
	if len(exec.actions) != 0 {
		t.Fatalf("reservation touched a host unit on ambiguous evidence: %v", exec.actions)
	}
	if len(local.stopped) != 0 {
		t.Fatalf("reservation treated the external engine as a managed service: %v", local.stopped)
	}
	entry := externalManifestEntry(t, readManifestMap(t, h.ConfigDir), "ollama.service")
	if entry != nil {
		if job, tagged := entry["evicted_by_job"]; tagged {
			t.Fatalf("ambiguous external unit was tagged %v", job)
		}
	}
}
