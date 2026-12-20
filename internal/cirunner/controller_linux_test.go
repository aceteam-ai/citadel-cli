//go:build linux

package cirunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBroker stands in for the control-plane runner broker (aceteam#13241).
type fakeBroker struct {
	mu       sync.Mutex
	mints    []MintRequest
	releases []int64
	err      error
	next     int64
}

func (b *fakeBroker) Mint(ctx context.Context, req MintRequest) (MintResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil {
		return MintResult{}, b.err
	}
	b.mints = append(b.mints, req)
	b.next++
	return MintResult{
		RunnerID: 1000 + b.next, RunnerName: "citadel-node-" + req.SlotID,
		Labels: []string{"arc-runner-set", "site-home", "citadel"}, JITConfig: NewSecret(sentinelJIT),
	}, nil
}

func (b *fakeBroker) Release(ctx context.Context, id int64, reason string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.releases = append(b.releases, id)
	return nil
}

func (b *fakeBroker) counts() (int, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.mints), len(b.releases)
}

// startHandoff serves sup on a real unix socket in a temp dir.
func startHandoff(t *testing.T, sup *Supervisor, allow []int) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cih")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "handoff.sock")
	ctx, cancel := context.WithCancel(context.Background())
	srv := &HandoffServer{Path: path, GID: -1, AllowUIDs: allow, Handle: sup.Handle}
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, "socket", func() bool { _, err := os.Stat(path); return err == nil })
	return path
}

type desiredBox struct {
	mu sync.Mutex
	d  Desired
}

func (b *desiredBox) get() Desired  { b.mu.Lock(); defer b.mu.Unlock(); return b.d }
func (b *desiredBox) set(d Desired) { b.mu.Lock(); b.d = d; b.mu.Unlock() }
func ready() ProvisionState         { return ProvisionState{Status: ProvisionReady} }
func mustPolicy(t *testing.T, c map[string]string) Policy {
	t.Helper()
	p, err := ParsePolicy(policyConfig(c))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

type rig struct {
	eng    *fakeEngine
	sup    *Supervisor
	broker *fakeBroker
	box    *desiredBox
	ctl    *Controller
	ids    int
}

func newRig(t *testing.T, preflight func() error) *rig {
	t.Helper()
	r := &rig{eng: newFakeEngine(), broker: &fakeBroker{}, box: &desiredBox{}}
	r.sup = newTestSupervisor(t, r.eng, preflight)
	path := startHandoff(t, r.sup, []int{os.Getuid()})
	ctl, err := NewController(ControllerConfig{
		Desired: r.box.get, Broker: r.broker, Supervisor: SocketClient{Path: path, ExpectedUID: os.Getuid()},
		Provisioning: ready, OS: "Linux", Arch: "X64",
		NewSlotID: func() string { r.ids++; return "slot0" + string(rune('0'+r.ids)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	r.ctl = ctl
	return r
}

func TestControllerArmsWarmSlotOverRealSocket(t *testing.T) {
	r := newRig(t, nil)
	r.box.set(Desired{Present: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-set", KeySite: "home"})})
	r.ctl.Tick(context.Background())

	if mints, _ := r.broker.counts(); mints != 1 {
		t.Fatalf("want one mint, got %d", mints)
	}
	req := r.broker.mints[0]
	if req.WorkFolder != filepath.Join(r.sup.cfg.SlotsRoot, req.SlotID, "work") || req.OS != "Linux" || req.Arch != "X64" {
		t.Fatalf("mint request: %+v", req)
	}
	p := r.eng.proc(req.SlotID)
	if p == nil || p.stdin.String() != sentinelJIT+"\n" {
		t.Fatal("the runner config did not reach the slot through the handoff socket")
	}
	assertNoSentinelOnDisk(t, r.sup.cfg.SlotsRoot)
	snap := r.ctl.Snapshot()
	if snap == nil || snap.State != StateActive || len(snap.Slots) != 1 || snap.Slots[0].RunnerName != "citadel-node-"+req.SlotID {
		t.Fatalf("snapshot: %+v", snap)
	}
	if strings.Contains(snapString(snap), sentinelJIT) {
		t.Fatal("snapshot carries the runner config")
	}

	// A warm slot already exists: no second mint.
	r.ctl.Tick(context.Background())
	if mints, _ := r.broker.counts(); mints != 1 {
		t.Fatalf("an idle warm slot must not be doubled, mints=%d", mints)
	}

	// The slot takes a job and finishes; the next pass collects the facts
	// and re-arms a fresh warm slot.
	p.say("2026-12-19 10:00:05Z: Running job: build")
	p.say("2026-12-19 10:01:00Z: Job build completed with result: Failed")
	p.exitNow()
	waitFor(t, "slot gone", func() bool { return len(r.sup.Status(0).Slots) == 0 })
	r.ctl.Tick(context.Background())
	snap = r.ctl.Snapshot()
	if len(snap.RecentJobs) != 1 || snap.RecentJobs[0].Conclusion != ConclusionFailure || snap.LastJobFinishedAt == nil {
		t.Fatalf("job facts not collected: %+v", snap.RecentJobs)
	}
	if mints, _ := r.broker.counts(); mints != 2 {
		t.Fatalf("warm slot not re-armed after the job, mints=%d", mints)
	}
}

func TestControllerDisabledTransitionResetsEmptyAccount(t *testing.T) {
	r := newRig(t, nil)
	resets := 0
	r.ctl.cfg.Supervisor = supervisorFunc(func(ctx context.Context, req Request) (Response, error) {
		if req.Op == OpRetireAll {
			resets++
		}
		return r.sup.Handle(ctx, req), nil
	})
	r.box.set(Desired{Present: true, Stopped: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-set"})})
	r.ctl.Tick(context.Background())
	if resets != 1 {
		t.Fatalf("disable did not reset an empty account: %d", resets)
	}
	r.ctl.Tick(context.Background())
	if resets != 1 {
		t.Fatalf("unchanged disabled policy reset repeatedly: %d", resets)
	}
}

func snapString(s *Snapshot) string {
	var b strings.Builder
	for _, sl := range s.Slots {
		b.WriteString(sl.RunnerName + strings.Join(sl.Labels, ","))
	}
	return b.String() + s.LastError
}

func TestControllerDisableRetiresAndReleases(t *testing.T) {
	r := newRig(t, nil)
	pol := mustPolicy(t, map[string]string{KeyPools: "arc-runner-set"})
	r.box.set(Desired{Present: true, Policy: pol})
	r.ctl.Tick(context.Background())
	id := r.broker.mints[0].SlotID

	r.box.set(Desired{Present: true, Stopped: true, Policy: pol})
	r.ctl.Tick(context.Background())
	waitFor(t, "slot retired", func() bool { return len(r.sup.Status(0).Slots) == 0 })
	if !r.eng.ranWith("stop", "--ignore") {
		t.Fatal("idle slot not stopped")
	}
	if _, rel := r.broker.counts(); rel != 1 {
		t.Fatalf("idle registration %s not released", id)
	}
	r.ctl.Tick(context.Background())
	if s := r.ctl.Snapshot(); s == nil || s.State != StateDisabled || len(s.Slots) != 0 {
		t.Fatalf("disabled snapshot: %+v", s)
	}
	if mints, _ := r.broker.counts(); mints != 1 {
		t.Fatal("a disabled role minted")
	}

	// Module removed entirely: no ci block once nothing runs.
	r.box.set(Desired{})
	r.ctl.Tick(context.Background())
	if s := r.ctl.Snapshot(); s != nil {
		t.Fatalf("absent module with no slots must report no ci block: %+v", s)
	}
}

func TestControllerAbsentModuleRetiresLeftoverSlots(t *testing.T) {
	r := newRig(t, nil)
	r.box.set(Desired{Present: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-set"})})
	r.ctl.Tick(context.Background())
	r.box.set(Desired{})
	r.ctl.Tick(context.Background())
	waitFor(t, "slot retired", func() bool { return len(r.sup.Status(0).Slots) == 0 })
}

func TestControllerRefusesWithoutReadySupervisor(t *testing.T) {
	r := newRig(t, func() error { return errors.New("network confinement for the CI account is not applied") })
	r.box.set(Desired{Present: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-set"})})
	r.ctl.Tick(context.Background())
	if mints, _ := r.broker.counts(); mints != 0 {
		t.Fatal("minted a runner config for a supervisor that refuses slots")
	}
	if s := r.ctl.Snapshot(); s.State != StateError || !strings.Contains(s.LastError, "confinement") {
		t.Fatalf("snapshot: %+v", s)
	}
}

func TestControllerUnprovisionedAndDeclaredSessions(t *testing.T) {
	broker := &fakeBroker{}
	calls := 0
	sup := supervisorFunc(func(ctx context.Context, req Request) (Response, error) {
		calls++
		return Response{}, errors.New("unreachable")
	})
	ctl, _ := NewController(ControllerConfig{
		Desired: func() Desired {
			return Desired{Present: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-set"})}
		},
		Broker: broker, Supervisor: sup,
		Provisioning: func() ProvisionState {
			return ProvisionState{Status: ProvisionMissing, Command: ProvisionCommand, Detail: "the CI account does not exist"}
		},
	})
	ctl.Tick(context.Background())
	s := ctl.Snapshot()
	if s.State != StateUnprovisioned || s.Provisioning.Command != ProvisionCommand || calls != 0 {
		t.Fatalf("unprovisioned: %+v calls=%d", s, calls)
	}

	ctl, _ = NewController(ControllerConfig{
		Desired: func() Desired {
			return Desired{Present: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-set"})}
		},
		Broker: broker, Supervisor: supervisorFunc(func(ctx context.Context, req Request) (Response, error) {
			return Response{OK: true, Status: &SupervisorStatus{Ready: true}}, nil
		}),
		Provisioning:     ready,
		SessionsDeclared: func() (bool, error) { return true, nil },
	})
	ctl.Tick(context.Background())
	if s := ctl.Snapshot(); s.State != StateRefused {
		t.Fatalf("declared sessions must refuse: %+v", s)
	}
	if m, _ := broker.counts(); m != 0 {
		t.Fatal("minted on a node with declared sessions")
	}
}

type supervisorFunc func(ctx context.Context, req Request) (Response, error)

func (f supervisorFunc) Call(ctx context.Context, req Request) (Response, error) { return f(ctx, req) }

func TestControllerMintFailureBacksOff(t *testing.T) {
	r := newRig(t, nil)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	r.ctl.cfg.Now = func() time.Time { return now }
	r.broker.err = errors.New("ci-runner broker: status 404: ci runner broker disabled")
	r.box.set(Desired{Present: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-set"})})
	r.ctl.Tick(context.Background())
	if s := r.ctl.Snapshot(); !strings.Contains(s.LastError, "broker") {
		t.Fatalf("mint error not surfaced: %+v", s)
	}
	r.broker.err = nil
	r.ctl.Tick(context.Background())
	if m, _ := r.broker.counts(); m != 0 {
		t.Fatal("retried the broker inside the backoff window")
	}
	now = now.Add(31 * time.Second)
	r.ctl.Tick(context.Background())
	if m, _ := r.broker.counts(); m != 1 {
		t.Fatal("did not retry after the backoff window")
	}
}

func TestControllerSlotDyingBeforeAJobBacksOffAndReleases(t *testing.T) {
	r := newRig(t, nil)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	r.ctl.cfg.Now = func() time.Time { return now }
	r.box.set(Desired{Present: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-set"})})
	r.ctl.Tick(context.Background())
	first := r.broker.mints[0].SlotID
	// The container exits at once (bad image, failed pull, refused config).
	r.eng.proc(first).exitNow()
	waitFor(t, "slot gone", func() bool { return len(r.sup.Status(0).Slots) == 0 })

	r.ctl.Tick(context.Background())
	if mints, rel := r.broker.counts(); mints != 1 || rel != 1 {
		t.Fatalf("want the dead registration released and no immediate re-mint, mints=%d releases=%d", mints, rel)
	}
	if s := r.ctl.Snapshot(); !strings.Contains(s.LastError, "exited before taking a job") {
		t.Fatalf("early exit not surfaced: %+v", s)
	}
	r.ctl.Tick(context.Background())
	if mints, _ := r.broker.counts(); mints != 1 {
		t.Fatal("re-minted inside the backoff window")
	}
	now = now.Add(31 * time.Second)
	r.ctl.Tick(context.Background())
	if mints, _ := r.broker.counts(); mints != 2 {
		t.Fatal("did not retry after the backoff window")
	}
}

func TestControllerPolicyChangeReplacesIdleSlot(t *testing.T) {
	r := newRig(t, nil)
	r.box.set(Desired{Present: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-set"})})
	r.ctl.Tick(context.Background())
	first := r.broker.mints[0].SlotID
	r.box.set(Desired{Present: true, Policy: mustPolicy(t, map[string]string{KeyPools: "arc-runner-medium"})})
	r.ctl.Tick(context.Background())
	waitFor(t, "old slot retired", func() bool {
		for _, s := range r.sup.Status(0).Slots {
			if s.ID == first {
				return false
			}
		}
		return true
	})
	if _, rel := r.broker.counts(); rel != 1 {
		t.Fatal("stale idle registration not released")
	}
	r.ctl.Tick(context.Background())
	if m, _ := r.broker.counts(); m != 2 {
		t.Fatalf("no slot re-armed under the new policy, mints=%d", m)
	}
}

func TestHandoffRefusesOtherUIDs(t *testing.T) {
	sup := newTestSupervisor(t, newFakeEngine(), nil)
	path := startHandoff(t, sup, []int{os.Getuid() + 12345})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := Call(ctx, path, Request{Op: OpStatus}); err == nil {
		t.Fatal("a peer outside the allowed uids got an answer")
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o660 {
		t.Fatalf("socket mode %v, want 0660", fi.Mode().Perm())
	}
}

func TestHandoffClientRefusesUntrustedServerUID(t *testing.T) {
	sup := newTestSupervisor(t, newFakeEngine(), nil)
	path := startHandoff(t, sup, []int{os.Getuid()})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := CallFromUID(ctx, path, os.Getuid()+12345, Request{Op: OpStatus}); err == nil || !strings.Contains(err.Error(), "refused server uid") {
		t.Fatalf("client sent a request to an untrusted server: %v", err)
	}
	if _, err := CallFromUID(ctx, path, os.Getuid(), Request{Op: OpStatus}); err != nil {
		t.Fatalf("trusted peer was rejected: %v", err)
	}
}
