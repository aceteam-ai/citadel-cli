package cirunner

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// reimageRig drives the controller's runtime hooks with a scripted
// supervisor; it needs no real socket, so it runs on every platform.
type reimageRig struct {
	mu        sync.Mutex
	desired   Desired
	prov      ProvisionState
	status    *SupervisorStatus
	reimages  []string
	removes   int
	reimageFn func(reason string) error
	removeErr error
	calls     []string
}

func (r *reimageRig) controller(t *testing.T) *Controller {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	c, err := NewController(ControllerConfig{
		Desired:      func() Desired { r.mu.Lock(); defer r.mu.Unlock(); return r.desired },
		Broker:       noopBroker{},
		Provisioning: func() ProvisionState { r.mu.Lock(); defer r.mu.Unlock(); return r.prov },
		Supervisor: supervisorCalls(func(_ context.Context, req Request) (Response, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.calls = append(r.calls, req.Op)
			if r.status == nil {
				return Response{}, errors.New("down")
			}
			cp := *r.status
			return Response{OK: true, Status: &cp}, nil
		}),
		Reimage: func(_ context.Context, reason string) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.reimages = append(r.reimages, reason)
			if r.reimageFn != nil {
				return r.reimageFn(reason)
			}
			return nil
		},
		Remove: func(context.Context) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.removes++
			return r.removeErr
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type supervisorCalls func(ctx context.Context, req Request) (Response, error)

func (f supervisorCalls) Call(ctx context.Context, req Request) (Response, error) { return f(ctx, req) }

type noopBroker struct{}

func (noopBroker) Mint(context.Context, MintRequest) (MintResult, error) {
	return MintResult{}, errors.New("no broker in this test")
}
func (noopBroker) Release(context.Context, int64, string) error { return nil }

func enabledPolicy(t *testing.T) Policy {
	t.Helper()
	p, err := ParsePolicy(policyConfig(nil))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestControllerReimagesOnSupervisorStart(t *testing.T) {
	r := &reimageRig{desired: Desired{Present: true, Policy: enabledPolicy(t)}, prov: ProvisionState{Status: ProvisionSupervisorDown}}
	r.reimageFn = func(string) error {
		r.prov = ProvisionState{Status: ProvisionReady}
		return nil
	}
	c := r.controller(t)
	c.Tick(context.Background())
	if len(r.reimages) != 1 || r.reimages[0] != "supervisor_start" {
		t.Fatalf("reimages = %v, want one supervisor_start", r.reimages)
	}
	if s := c.Snapshot(); s == nil || s.Provisioning.Status != ProvisionSupervisorDown || s.State != StateError {
		// The freshly started supervisor has not answered yet in this rig.
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestControllerSupervisorStartWithoutImageReportsProvisioning(t *testing.T) {
	r := &reimageRig{desired: Desired{Present: true, Policy: enabledPolicy(t)}, prov: ProvisionState{Status: ProvisionSupervisorDown}}
	r.reimageFn = func(string) error { return ErrNoImage }
	c := r.controller(t)
	c.Tick(context.Background())
	s := c.Snapshot()
	if s == nil || s.LastError != "" || s.State != StateUnprovisioned {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestControllerReimageFailureBacksOff(t *testing.T) {
	r := &reimageRig{desired: Desired{Present: true, Policy: enabledPolicy(t)}, prov: ProvisionState{Status: ProvisionSupervisorDown}}
	r.reimageFn = func(string) error { return errors.New("import failed") }
	c := r.controller(t)
	c.Tick(context.Background())
	c.Tick(context.Background())
	if len(r.reimages) != 1 {
		t.Fatalf("a failed re-import was retried without backoff: %v", r.reimages)
	}
	if s := c.Snapshot(); s == nil || !strings.Contains(s.LastError, "re-import") {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestControllerReimagesAfterFailedReset(t *testing.T) {
	r := &reimageRig{
		desired: Desired{Present: true, Policy: enabledPolicy(t)},
		prov:    ProvisionState{Status: ProvisionReady},
		status:  &SupervisorStatus{Ready: false, NotReadyReason: ResetFailedReason + ": engine not empty", MaxSlots: 1},
	}
	c := r.controller(t)
	c.Tick(context.Background())
	if len(r.reimages) != 1 || r.reimages[0] != "reset_failed" {
		t.Fatalf("reimages = %v, want reset_failed", r.reimages)
	}
	// Another not-ready reason (a missing firewall) is not a reset failure.
	r.status.NotReadyReason = "firewall marker missing"
	c.Tick(context.Background())
	if len(r.reimages) != 1 {
		t.Fatalf("re-imported for a non-reset reason: %v", r.reimages)
	}
}

func TestControllerReimagesOnceOnDisable(t *testing.T) {
	pol := enabledPolicy(t)
	r := &reimageRig{
		desired: Desired{Present: true, Policy: pol, Stopped: true},
		prov:    ProvisionState{Status: ProvisionReady},
		status:  &SupervisorStatus{Ready: true, MaxSlots: 1},
	}
	c := r.controller(t)
	c.Tick(context.Background())
	c.Tick(context.Background())
	if len(r.reimages) != 1 || r.reimages[0] != "disabled" {
		t.Fatalf("reimages = %v, want one disabled", r.reimages)
	}
	if s := c.Snapshot(); s == nil || s.State != StateDisabled {
		t.Fatalf("snapshot = %+v", s)
	}
	// The in-distro reset ran before the re-import.
	if !containsOp(r.calls, OpRetireAll) {
		t.Fatalf("calls = %v, want a retire-all reset before the re-import", r.calls)
	}
}

func TestControllerDisableDoesNotReimageWhileSlotsDrain(t *testing.T) {
	r := &reimageRig{
		desired: Desired{Present: true, Policy: enabledPolicy(t), Stopped: true},
		prov:    ProvisionState{Status: ProvisionReady},
		status:  &SupervisorStatus{Ready: true, MaxSlots: 1, Slots: []SlotStatus{{ID: "abc", State: SlotBusy}}},
	}
	c := r.controller(t)
	c.Tick(context.Background())
	if len(r.reimages) != 0 {
		t.Fatalf("re-imported under a busy slot: %v", r.reimages)
	}
}

func TestControllerRemovesRuntimeWhenAbsent(t *testing.T) {
	r := &reimageRig{prov: ProvisionState{Status: ProvisionReady}, status: &SupervisorStatus{Ready: true, MaxSlots: 1}}
	c := r.controller(t)
	c.Tick(context.Background())
	c.Tick(context.Background())
	if r.removes != 1 {
		t.Fatalf("removes = %d, want exactly one", r.removes)
	}
	if c.Snapshot() != nil {
		t.Fatal("an absent module left a ci block")
	}
	// Present again, then absent again: removed again.
	r.desired = Desired{Present: true, Policy: enabledPolicy(t), Stopped: true}
	c.Tick(context.Background())
	r.desired = Desired{}
	c.Tick(context.Background())
	if r.removes != 2 {
		t.Fatalf("removes = %d after a second absence, want 2", r.removes)
	}
}

func TestControllerAbsentWaitsForBusySlotBeforeRemove(t *testing.T) {
	r := &reimageRig{prov: ProvisionState{Status: ProvisionReady}, status: &SupervisorStatus{Ready: true, MaxSlots: 1, Slots: []SlotStatus{{ID: "abc", State: SlotBusy}}}}
	c := r.controller(t)
	c.Tick(context.Background())
	if r.removes != 0 {
		t.Fatal("removed the runtime under a busy slot")
	}
	if s := c.Snapshot(); s == nil || s.State != StateDraining {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestControllerRemoveRetriesAfterFailure(t *testing.T) {
	r := &reimageRig{prov: ProvisionState{Status: ProvisionMissing}, removeErr: errors.New("busy")}
	c := r.controller(t)
	c.Tick(context.Background())
	r.removeErr = nil
	c.Tick(context.Background())
	c.Tick(context.Background())
	if r.removes != 2 {
		t.Fatalf("removes = %d, want a retry then nothing", r.removes)
	}
}

func TestControllerWithoutHooksNeverReimages(t *testing.T) {
	// The Linux controller passes no hooks: a failed reset stays an error.
	c, err := NewController(ControllerConfig{
		Desired:      func() Desired { return Desired{Present: true, Policy: enabledPolicy(t)} },
		Broker:       noopBroker{},
		Provisioning: func() ProvisionState { return ProvisionState{Status: ProvisionReady} },
		Supervisor: supervisorCalls(func(context.Context, Request) (Response, error) {
			return Response{OK: true, Status: &SupervisorStatus{NotReadyReason: ResetFailedReason + ": x"}}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Tick(context.Background())
	if s := c.Snapshot(); s == nil || s.State != StateError || strings.Contains(s.LastError, "re-import") {
		t.Fatalf("snapshot = %+v", s)
	}
}

func containsOp(ops []string, op string) bool {
	for _, o := range ops {
		if o == op {
			return true
		}
	}
	return false
}
