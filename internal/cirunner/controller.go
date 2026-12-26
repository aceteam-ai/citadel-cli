package cirunner

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// MintRequest is what the worker asks the broker for: one single-use JIT
// runner config for one slot. The requested repository must be allowed by
// the control plane policy; labels and runner group are broker decisions.
type MintRequest struct {
	Repo       string
	SlotID     string
	WorkFolder string
	OS         string
	Arch       string
}

// MintResult is the broker's answer.
type MintResult struct {
	RunnerID   int64
	RunnerName string
	Labels     []string
	JITConfig  Secret
}

// Broker is the control-plane runner broker as the worker sees it.
type Broker interface {
	Mint(ctx context.Context, req MintRequest) (MintResult, error)
	// Release asks the control plane to delete a registered runner that
	// never took a job (an idle slot retired). Best effort.
	Release(ctx context.Context, runnerID int64, reason string) error
}

// SupervisorClient sends one handoff request.
type SupervisorClient interface {
	Call(ctx context.Context, req Request) (Response, error)
}

// SocketClient is the production SupervisorClient.
type SocketClient struct {
	Path string
	// ExpectedUID defaults to root. Tests can set it for a local fake server.
	ExpectedUID int
}

// Call implements SupervisorClient.
func (s SocketClient) Call(ctx context.Context, req Request) (Response, error) {
	return CallFromUID(ctx, s.Path, s.ExpectedUID, req)
}

// Provisioning states, reported on the heartbeat with the exact command when
// the node still needs the one-time root step.
const (
	ProvisionReady          = "ready"
	ProvisionMissing        = "unprovisioned"
	ProvisionPendingRestart = "pending_worker_restart"
	ProvisionSupervisorDown = "supervisor_unreachable"
	ProvisionUnsupported    = "unsupported_platform"
)

// ProvisionCommand is the one-time root step for an existing node.
const ProvisionCommand = "sudo citadel ci-runner provision"

// ProvisionState is the provisioning part of the heartbeat block.
type ProvisionState struct {
	Status  string
	Command string
	Detail  string
}

// Controller states, reported on the heartbeat.
const (
	StateActive        = "active"
	StateDraining      = "draining"
	StateDisabled      = "disabled"
	StateUnprovisioned = "unprovisioned"
	StateRefused       = "refused"
	StateError         = "error"
	// StatePaused means a guard holds the role: no new slot is armed and
	// idle slots are retired, while busy slots finish their job.
	StatePaused = "paused"
)

// DefaultDrainDeadline is how long a busy slot may finish its job after the
// role is disabled before it is stopped (D5).
const DefaultDrainDeadline = 30 * time.Minute

// recentJobsKept bounds the job facts carried on the heartbeat.
const recentJobsKept = 20

// Desired is the converged ci-runner module state on this node.
type Desired struct {
	Present bool
	Stopped bool
	Policy  Policy
	Err     error
}

// ControllerConfig wires a Controller.
type ControllerConfig struct {
	Desired          func() Desired
	Broker           Broker
	Supervisor       SupervisorClient
	Provisioning     func() ProvisionState
	SessionsDeclared func() (bool, error)
	// Temperatures samples the sensors the thermal guard reads. It is called
	// once per pass, only when the policy has a thermal guard, and need only
	// sample the sensors whose max is set. Nil reads as no sensor at all.
	Temperatures func(ThermalGuard) ThermalReading
	// SharedDesktop marks a node whose desktop a person also uses (Windows).
	// Such a node offers slots only under a positive
	// guards.owner_active.idle_minutes, and only while UserIdle reports the
	// user away at least that long.
	SharedDesktop bool
	// UserIdle reports how long the desktop has had no input. It is read once
	// per pass on a shared desktop. Nil, or ok false, refuses the role there.
	UserIdle func() (time.Duration, bool)
	// Reimage, when set, replaces the whole slot runtime with a fresh copy of
	// its signed image and starts the supervisor in it (a WSL2 distro on
	// Windows). The controller calls it when the supervisor is down (its
	// start), when the supervisor reports a failed job account reset, and on
	// every transition to disabled. Nil keeps the in-place reset only (Linux).
	Reimage func(ctx context.Context, reason string) error
	// Remove, when set, deletes the slot runtime once the module is absent and
	// no slot is left. It must spawn nothing when there is nothing to remove,
	// since it also runs on nodes that never had the module.
	Remove        func(ctx context.Context) error
	OS            string
	Arch          string
	Interval      time.Duration
	DrainDeadline time.Duration
	Now           func() time.Time
	Log           func(format string, args ...any)
	NewSlotID     func() string
}

// Snapshot is the controller's view for the heartbeat.
type Snapshot struct {
	Role              string
	Enabled           bool
	Pools             []string
	Site              string
	MaxJobs           int
	State             string
	Provisioning      ProvisionState
	Slots             []SlotStatus
	PauseReasons      []PauseReason
	RecentJobs        []JobFacts
	LastJobFinishedAt *time.Time
	LastError         string
}

// Controller converges the ci-runner policy into warm slots. It runs in the
// worker and never runs a container itself.
type Controller struct {
	cfg               ControllerConfig
	mu                sync.Mutex
	snap              *Snapshot
	lastSeq           uint64
	jobs              []JobFacts
	backoff           time.Duration
	nextMint          time.Time
	nudge             chan struct{}
	tickMu            sync.Mutex
	disabledResetDone bool
	thermal           thermalState
	// removed records a successful Remove for the current absence.
	removed bool
	// nextReimage holds back a Reimage after one failed.
	reimageBackoff time.Duration
	nextReimage    time.Time
}

// ErrNoImage is returned by a Reimage hook that has no retained image to
// import; the provisioning state then tells the operator what to run.
var ErrNoImage = errors.New("no retained runtime image")

// reimage runs the Reimage hook with its own backoff.
func (c *Controller) reimage(ctx context.Context, reason string) error {
	if c.cfg.Reimage == nil {
		return nil
	}
	if c.cfg.Now().Before(c.nextReimage) {
		return errors.New("waiting to retry the runtime re-import")
	}
	if err := c.cfg.Reimage(ctx, reason); err != nil {
		switch {
		case c.reimageBackoff == 0:
			c.reimageBackoff = 30 * time.Second
		case c.reimageBackoff < 10*time.Minute:
			c.reimageBackoff = min(c.reimageBackoff*2, 10*time.Minute)
		}
		c.nextReimage = c.cfg.Now().Add(c.reimageBackoff)
		return err
	}
	c.reimageBackoff = 0
	c.nextReimage = time.Time{}
	c.cfg.Log("ci-runner: re-imported the slot runtime (%s)", reason)
	return nil
}

// removeRuntime runs the Remove hook once per absence.
func (c *Controller) removeRuntime(ctx context.Context) error {
	if c.cfg.Remove == nil || c.removed {
		return nil
	}
	if err := c.cfg.Remove(ctx); err != nil {
		c.cfg.Log("ci-runner: remove the slot runtime: %v (retried next pass)", err)
		return err
	}
	c.removed = true
	return nil
}

// NewController validates cfg.
func NewController(cfg ControllerConfig) (*Controller, error) {
	if cfg.Desired == nil || cfg.Broker == nil || cfg.Supervisor == nil || cfg.Provisioning == nil {
		return nil, errors.New("ci-runner controller: desired, broker, supervisor and provisioning are required")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = 15 * time.Second
	}
	if cfg.DrainDeadline <= 0 {
		cfg.DrainDeadline = DefaultDrainDeadline
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	if cfg.NewSlotID == nil {
		cfg.NewSlotID = randomSlotID
	}
	if cfg.SessionsDeclared == nil {
		cfg.SessionsDeclared = func() (bool, error) { return false, nil }
	}
	if cfg.Temperatures == nil {
		cfg.Temperatures = func(ThermalGuard) ThermalReading { return ThermalReading{} }
	}
	if cfg.UserIdle == nil {
		cfg.UserIdle = func() (time.Duration, bool) { return 0, false }
	}
	return &Controller{cfg: cfg, nudge: make(chan struct{}, 1)}, nil
}

func randomSlotID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Hash identifies the label-relevant part of a policy. An idle slot armed
// under a different hash is retired and re-armed.
func (p Policy) Hash() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s|%s", p.Role, strings.Join(p.Pools, ","), p.Site, strings.Join(p.Repos, ","), p.RunnerImage())
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// Run ticks until ctx is done.
func (c *Controller) Run(ctx context.Context) {
	t := time.NewTicker(c.cfg.Interval)
	defer t.Stop()
	c.Tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-c.nudge:
		}
		c.Tick(ctx)
	}
}

// Nudge asks for a pass now (after a module change).
func (c *Controller) Nudge() {
	select {
	case c.nudge <- struct{}{}:
	default:
	}
}

// Snapshot returns the heartbeat view, or nil when the node has no ci-runner
// module and no slots: such a node's heartbeat carries no ci block.
func (c *Controller) Snapshot() *Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.snap == nil {
		return nil
	}
	cp := *c.snap
	cp.Slots = append([]SlotStatus(nil), c.snap.Slots...)
	cp.RecentJobs = append([]JobFacts(nil), c.snap.RecentJobs...)
	return &cp
}

func (c *Controller) publish(s *Snapshot) {
	c.mu.Lock()
	c.snap = s
	c.mu.Unlock()
}

// RetireAll retires every slot: idle ones now, busy ones after their job or
// the drain deadline. Used when the module is disabled or removed.
func (c *Controller) RetireAll(ctx context.Context) error {
	resp, err := c.cfg.Supervisor.Call(ctx, Request{Op: OpStatus})
	if err != nil {
		return err
	}
	idle := idleRunners(resp.Status)
	resp, err = c.cfg.Supervisor.Call(ctx, Request{Op: OpRetireAll, DrainDeadlineSeconds: int(c.cfg.DrainDeadline / time.Second)})
	if err != nil {
		return err
	}
	if !resp.OK {
		return errors.New(resp.Error)
	}
	c.releaseRunners(ctx, idle, "role_disabled")
	return nil
}

func idleRunners(st *SupervisorStatus) []int64 {
	if st == nil {
		return nil
	}
	var out []int64
	for _, s := range st.Slots {
		if s.StartedAt == nil && s.RunnerID != 0 {
			out = append(out, s.RunnerID)
		}
	}
	return out
}

func (c *Controller) releaseRunners(ctx context.Context, ids []int64, reason string) {
	for _, id := range ids {
		if err := c.cfg.Broker.Release(ctx, id, reason); err != nil {
			c.cfg.Log("ci-runner: release of an idle runner registration failed: %v", err)
		}
	}
}

// Tick runs one convergence pass.
func (c *Controller) Tick(ctx context.Context) {
	c.tickMu.Lock()
	defer c.tickMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	d := c.cfg.Desired()
	if !d.Present {
		c.tickAbsent(ctx)
		return
	}
	c.removed = false
	pol := d.Policy
	snap := &Snapshot{
		Role: pol.Role, Enabled: pol.Enabled && !d.Stopped, Pools: pol.Pools,
		Site: pol.Site, MaxJobs: pol.MaxJobs,
	}
	if d.Err != nil {
		snap.State = StateError
		snap.LastError = d.Err.Error()
		c.publish(c.withJobs(snap))
		return
	}
	want := pol.RunsSlots() && !d.Stopped
	if want {
		declared, err := c.cfg.SessionsDeclared()
		switch {
		case err != nil:
			want = false
			snap.State = StateRefused
			snap.LastError = "could not read declared sessions; CI slots refused"
		case declared:
			want = false
			snap.State = StateRefused
			snap.LastError = "this node declares agent sessions; CI slots run only on dedicated CI nodes"
		}
	}
	var owner ownerVerdict
	if want {
		owner = evaluateOwner(c.cfg.SharedDesktop, pol.OwnerIdle, c.cfg.UserIdle)
		if owner.refuse {
			want = false
			snap.State = StateRefused
			snap.LastError = owner.lastError
			if owner.reason != nil {
				snap.PauseReasons = []PauseReason{*owner.reason}
			}
		}
	}
	var thermal thermalVerdict
	if want && pol.Thermal != nil {
		thermal = c.thermal.evaluate(pol.Thermal, c.cfg.Temperatures(*pol.Thermal), c.cfg.Now())
		if thermal.refuse {
			want = false
			snap.State = StateRefused
			snap.LastError = "the thermal guard is required but no CPU temperature sensor could be read; CI slots refused"
			snap.PauseReasons = []PauseReason{*thermal.reason}
		}
	} else {
		c.thermal = thermalState{}
	}
	if want {
		c.disabledResetDone = false
	}
	snap.Provisioning = c.cfg.Provisioning()
	if snap.Provisioning.Status == ProvisionSupervisorDown && c.cfg.Reimage != nil {
		// A supervisor start always begins from a fresh import.
		if err := c.reimage(ctx, "supervisor_start"); err == nil {
			snap.Provisioning = c.cfg.Provisioning()
		} else if !errors.Is(err, ErrNoImage) {
			snap.LastError = "re-import the slot runtime: " + err.Error()
		}
	}
	if snap.Provisioning.Status != ProvisionReady {
		if snap.State == "" {
			snap.State = StateUnprovisioned
			if !want {
				snap.State = StateDisabled
			}
		}
		c.publish(c.withJobs(snap))
		return
	}
	resp, err := c.cfg.Supervisor.Call(ctx, Request{Op: OpStatus, SinceSeq: c.lastSeq})
	if err != nil || resp.Status == nil {
		snap.Provisioning = ProvisionState{Status: ProvisionSupervisorDown, Detail: "the CI supervisor is not answering on its handoff socket"}
		if snap.State == "" {
			snap.State = StateError
		}
		c.publish(c.withJobs(snap))
		return
	}
	st := resp.Status
	failed := c.collect(st)
	snap.Slots = st.Slots
	if len(failed) > 0 {
		// A slot that dies before taking a job would otherwise be re-minted
		// every pass: back off, and give the unused registrations back.
		c.releaseRunners(ctx, failed, "arm_failed")
		c.bumpBackoff()
		snap.LastError = "a runner slot exited before taking a job; retrying with backoff"
	}

	if !want {
		// Even an empty tracked slot list is not proof that a job-created
		// container is gone. Reset once on every transition to disabled.
		if len(st.Slots) == 0 && !c.disabledResetDone {
			if err := c.RetireAll(ctx); err != nil {
				snap.LastError = "reset job account on disable: " + err.Error()
				snap.State = StateError
			} else if err := c.reimage(ctx, "disabled"); err != nil {
				snap.LastError = "re-import the slot runtime on disable: " + err.Error()
				snap.State = StateError
			} else {
				c.disabledResetDone = true
			}
		}
		if len(st.Slots) > 0 {
			if err := c.RetireAll(ctx); err != nil {
				snap.LastError = "retire slots: " + err.Error()
			}
			if snap.State == "" {
				snap.State = StateDraining
			}
		} else if snap.State == "" {
			snap.State = StateDisabled
		}
		c.publish(c.withJobs(snap))
		return
	}
	if !st.Ready {
		snap.State = StateError
		snap.LastError = "supervisor refuses slots: " + st.NotReadyReason
		if c.cfg.Reimage != nil && strings.HasPrefix(st.NotReadyReason, ResetFailedReason) {
			// The in-place reset could not prove the account clean: replace
			// the whole runtime instead of trusting it again.
			if err := c.reimage(ctx, "reset_failed"); err != nil {
				snap.LastError += "; re-import the slot runtime: " + err.Error()
			}
		}
		c.publish(c.withJobs(snap))
		return
	}

	if thermal.paused || owner.paused {
		// Refuse, not kill: busy slots finish; idle registrations go back.
		reason := "retired_idle"
		if thermal.paused {
			reason = "thermal_pause"
		}
		for _, s := range st.Slots {
			if s.StartedAt == nil && s.State != SlotDraining {
				c.retireOne(ctx, s, reason)
			}
		}
		snap.State = StatePaused
		if thermal.paused {
			snap.PauseReasons = append(snap.PauseReasons, *thermal.reason)
		}
		if owner.paused {
			snap.PauseReasons = append(snap.PauseReasons, *owner.reason)
		}
		c.publish(c.withJobs(snap))
		return
	}

	hash := pol.Hash()
	limit := pol.MaxJobs
	if st.MaxSlots > 0 && st.MaxSlots < limit {
		limit = st.MaxSlots
	}
	live, idleCurrent := 0, 0
	for _, s := range st.Slots {
		live++
		if s.StartedAt != nil || s.State == SlotDraining {
			continue
		}
		if s.PolicyHash != hash || live > limit {
			c.retireOne(ctx, s, "policy_changed")
			continue
		}
		idleCurrent++
	}
	snap.State = StateActive
	if idleCurrent == 0 && live < limit && !c.cfg.Now().Before(c.nextMint) {
		if err := c.arm(ctx, pol, st); err != nil {
			snap.LastError = err.Error()
			c.bumpBackoff()
		} else {
			c.backoff = 0
			c.nextMint = time.Time{}
			if r, err := c.cfg.Supervisor.Call(ctx, Request{Op: OpStatus, SinceSeq: c.lastSeq}); err == nil && r.Status != nil {
				c.collect(r.Status)
				snap.Slots = r.Status.Slots
			}
		}
	}
	c.publish(c.withJobs(snap))
}

func (c *Controller) tickAbsent(ctx context.Context) {
	// The module is gone. Retire anything a previous policy left running;
	// once nothing is left, the heartbeat carries no ci block at all.
	if c.cfg.Provisioning().Status != ProvisionReady {
		// No supervisor answers, so no slot can be running a job: remove
		// what a previous policy left behind.
		_ = c.removeRuntime(ctx)
		c.publish(nil)
		return
	}
	resp, err := c.cfg.Supervisor.Call(ctx, Request{Op: OpStatus, SinceSeq: c.lastSeq})
	if err != nil || resp.Status == nil {
		_ = c.removeRuntime(ctx)
		c.publish(nil)
		return
	}
	c.collect(resp.Status)
	if len(resp.Status.Slots) == 0 {
		if !c.disabledResetDone {
			if err := c.RetireAll(ctx); err != nil {
				c.publish(c.withJobs(&Snapshot{State: StateError, LastError: "reset job account on removal: " + err.Error(), Provisioning: ProvisionState{Status: ProvisionReady}}))
				return
			}
			c.disabledResetDone = true
		}
		if err := c.removeRuntime(ctx); err != nil {
			c.publish(c.withJobs(&Snapshot{State: StateError, LastError: "remove the slot runtime: " + err.Error(), Provisioning: ProvisionState{Status: ProvisionReady}}))
			return
		}
		c.publish(nil)
		return
	}
	snap := &Snapshot{State: StateDraining, Slots: resp.Status.Slots, Provisioning: ProvisionState{Status: ProvisionReady}}
	if err := c.RetireAll(ctx); err != nil {
		snap.LastError = "retire slots: " + err.Error()
	}
	c.publish(c.withJobs(snap))
}

func (c *Controller) retireOne(ctx context.Context, s SlotStatus, reason string) {
	resp, err := c.cfg.Supervisor.Call(ctx, Request{Op: OpRetire, SlotID: s.ID})
	if err != nil || !resp.OK {
		return
	}
	if s.RunnerID != 0 {
		c.releaseRunners(ctx, []int64{s.RunnerID}, reason)
	}
}

func (c *Controller) arm(ctx context.Context, pol Policy, st *SupervisorStatus) error {
	if len(pol.Repos) == 0 {
		return fmt.Errorf("ci-runner: policy has no repository")
	}
	id := c.cfg.NewSlotID()
	if !ValidSlotID(id) {
		return errors.New("ci-runner: generated an invalid slot id")
	}
	budget := BudgetFor(pol.Pools)
	res, err := c.cfg.Broker.Mint(ctx, MintRequest{
		Repo:       pol.Repos[0],
		SlotID:     id,
		WorkFolder: filepath.Join(st.SlotsRoot, id, "work"),
		OS:         c.cfg.OS,
		Arch:       c.cfg.Arch,
	})
	if err != nil {
		return fmt.Errorf("runner broker: %w", err)
	}
	if res.JITConfig.Empty() {
		return errors.New("runner broker returned no runner config")
	}
	resp, err := c.cfg.Supervisor.Call(ctx, Request{Op: OpArm, Arm: &ArmRequest{
		SlotID: id, Image: pol.RunnerImage(),
		VCPU: budget.VCPU, MemoryMB: budget.MemoryMB, PidsLimit: budget.PidsLimit,
		RunnerID: res.RunnerID, RunnerName: res.RunnerName, Labels: res.Labels,
		PolicyHash: pol.Hash(), JITConfig: res.JITConfig,
	}})
	if err == nil && !resp.OK {
		err = errors.New(resp.Error)
	}
	if err != nil {
		if res.RunnerID != 0 {
			c.releaseRunners(ctx, []int64{res.RunnerID}, "arm_failed")
		}
		return fmt.Errorf("arm slot: %w", err)
	}
	c.cfg.Log("ci-runner: armed a warm slot (%s)", res.RunnerName)
	return nil
}

func (c *Controller) bumpBackoff() {
	switch {
	case c.backoff == 0:
		c.backoff = 30 * time.Second
	case c.backoff < 10*time.Minute:
		c.backoff *= 2
		if c.backoff > 10*time.Minute {
			c.backoff = 10 * time.Minute
		}
	}
	c.nextMint = c.cfg.Now().Add(c.backoff)
}

// collect folds new job facts into the recent-jobs ring and returns the
// registrations of slots that failed before taking a job.
func (c *Controller) collect(st *SupervisorStatus) []int64 {
	if st.LastSeq < c.lastSeq {
		// The supervisor restarted and its sequence began again.
		c.lastSeq = 0
	}
	seen := c.lastSeq
	for _, j := range st.Jobs {
		if j.Seq <= seen {
			continue
		}
		c.jobs = append(c.jobs, j)
		if j.Seq > c.lastSeq {
			c.lastSeq = j.Seq
		}
	}
	var failed []int64
	for _, f := range st.Failures {
		if f.Seq <= seen {
			continue
		}
		if f.RunnerID != 0 {
			failed = append(failed, f.RunnerID)
		}
		if f.Seq > c.lastSeq {
			c.lastSeq = f.Seq
		}
	}
	if len(c.jobs) > recentJobsKept {
		c.jobs = append([]JobFacts(nil), c.jobs[len(c.jobs)-recentJobsKept:]...)
	}
	return failed
}

func (c *Controller) withJobs(s *Snapshot) *Snapshot {
	s.RecentJobs = append([]JobFacts(nil), c.jobs...)
	for i := range c.jobs {
		f := c.jobs[i].FinishedAt
		if s.LastJobFinishedAt == nil || f.After(*s.LastJobFinishedAt) {
			s.LastJobFinishedAt = &f
		}
	}
	return s
}
