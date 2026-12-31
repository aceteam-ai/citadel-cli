package cirunner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// SlotProc is a running slot container process (the attached engine run).
type SlotProc interface {
	// Stdin is the container's stdin. The supervisor writes the JIT config
	// line to it once and closes it.
	Stdin() io.WriteCloser
	// Output is the merged stdout and stderr of the attached run. It reaches
	// EOF when the process exits.
	Output() io.Reader
	// Wait waits for the process to exit.
	Wait() error
}

// Engine is the container engine as the supervisor uses it. The production
// implementation (NewPodmanEngine) builds every command through the
// catalog.ContainerRuntime seam.
type Engine interface {
	Start(ctx context.Context, args []string) (SlotProc, error)
	Run(ctx context.Context, args ...string) error
}

// SupervisorConfig wires a Supervisor.
type SupervisorConfig struct {
	Engine       Engine
	SlotsRoot    string
	EngineSocket string
	// Reset destroys the complete job account state and verifies it is empty.
	// Production requires it; nil is only used by isolated engine tests.
	Reset            func(context.Context) error
	SlotUID, SlotGID int
	// MaxSlots is the supervisor's own cap, independent of policy.
	MaxSlots int
	// Preflight returns nil when slots may run. It is evaluated before every
	// arm and on every status read, so a lost precondition (firewall, cgroup
	// delegation) stops new slots immediately. Required.
	Preflight func() error
	OS        string
	Arch      string
	Now       func() time.Time
	Log       func(format string, args ...any)
	// StopTimeout is the grace an idle slot gets on retire.
	StopTimeout time.Duration
}

// maxRetainedJobs bounds the finished-job facts the supervisor keeps for the
// worker to collect.
const maxRetainedJobs = 64

type slot struct {
	status     SlotStatus
	spec       SlotSpec
	completed  bool
	conclusion string
	finishedAt time.Time
	retiring   bool
	finishing  bool
	drainTimer *time.Timer
	done       chan struct{}
}

// Supervisor runs the CI account's slot containers.
type Supervisor struct {
	cfg     SupervisorConfig
	mu      sync.Mutex
	slots   map[string]*slot
	jobs    []JobFacts
	fails   []SlotFailure
	seq     uint64
	wg      sync.WaitGroup
	ctx     context.Context
	stop    context.CancelFunc
	resetMu sync.Mutex
	dirty   string
}

// NewSupervisor validates cfg and returns a Supervisor.
func NewSupervisor(cfg SupervisorConfig) (*Supervisor, error) {
	if cfg.Engine == nil || cfg.Preflight == nil {
		return nil, errors.New("ci-runner supervisor: engine and preflight are required")
	}
	if cfg.SlotsRoot == "" || !filepath.IsAbs(cfg.SlotsRoot) {
		return nil, errors.New("ci-runner supervisor: slots root must be an absolute path")
	}
	if cfg.EngineSocket == "" {
		return nil, errors.New("ci-runner supervisor: engine socket is required")
	}
	if cfg.MaxSlots <= 0 {
		cfg.MaxSlots = 4
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	if cfg.StopTimeout <= 0 {
		cfg.StopTimeout = 10 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Supervisor{cfg: cfg, slots: map[string]*slot{}, ctx: ctx, stop: cancel}, nil
}

// Sweep removes slot containers and slot directories a previous supervisor
// left behind. A slot cannot survive its supervisor: its JIT registration is
// single use and its job (if any) is already lost.
func (s *Supervisor) Sweep(ctx context.Context) error {
	if s.cfg.Reset != nil {
		return s.reset(ctx)
	}
	if err := s.cfg.Engine.Run(ctx, "rm", "--force", "--filter", "label="+ContainerLabel); err != nil {
		s.cfg.Log("ci-runner: sweep of leftover slot containers failed: %v", err)
	}
	entries, err := os.ReadDir(s.cfg.SlotsRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return os.MkdirAll(s.cfg.SlotsRoot, 0o700)
		}
		return err
	}
	for _, e := range entries {
		if ValidSlotID(e.Name()) {
			s.removeSlotDir(ctx, filepath.Join(s.cfg.SlotsRoot, e.Name()))
		}
	}
	return nil
}

// Handle serves one handoff request.
func (s *Supervisor) Handle(ctx context.Context, req Request) Response {
	var err error
	switch req.Op {
	case OpStatus:
	case OpArm:
		err = s.arm(ctx, req.Arm)
	case OpRetire:
		s.resetMu.Lock()
		err = s.retire(req.SlotID, time.Duration(req.DrainDeadlineSeconds)*time.Second)
		s.resetMu.Unlock()
	case OpRetireAll:
		s.resetMu.Lock()
		s.retireAll(time.Duration(req.DrainDeadlineSeconds) * time.Second)
		s.mu.Lock()
		empty := len(s.slots) == 0
		s.mu.Unlock()
		if empty && s.cfg.Reset != nil {
			err = s.resetLocked(ctx)
		}
		s.resetMu.Unlock()
	default:
		err = fmt.Errorf("unknown op %q", req.Op)
	}
	st := s.Status(req.SinceSeq)
	if err != nil {
		return Response{OK: false, Error: err.Error(), Status: &st}
	}
	return Response{OK: true, Status: &st}
}

// Status reports slots and the job facts newer than sinceSeq.
func (s *Supervisor) Status(sinceSeq uint64) SupervisorStatus {
	st := SupervisorStatus{Ready: true, MaxSlots: s.cfg.MaxSlots, SlotsRoot: s.cfg.SlotsRoot}
	if err := s.cfg.Preflight(); err != nil {
		st.Ready = false
		st.NotReadyReason = err.Error()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dirty != "" {
		st.Ready = false
		st.NotReadyReason = s.dirty
		st.Slots = append(st.Slots, SlotStatus{ID: "unreconciled", State: SlotDraining})
	}
	for _, sl := range s.slots {
		st.Slots = append(st.Slots, sl.status)
	}
	sort.Slice(st.Slots, func(i, j int) bool { return st.Slots[i].ArmedAt.Before(st.Slots[j].ArmedAt) })
	for _, j := range s.jobs {
		if j.Seq > sinceSeq {
			st.Jobs = append(st.Jobs, j)
		}
	}
	for _, f := range s.fails {
		if f.Seq > sinceSeq {
			st.Failures = append(st.Failures, f)
		}
	}
	st.LastSeq = s.seq
	return st
}

func (s *Supervisor) arm(ctx context.Context, a *ArmRequest) error {
	if a == nil {
		return errors.New("arm: missing request")
	}
	if !ValidSlotID(a.SlotID) {
		return errors.New("arm: invalid slot id")
	}
	if a.JITConfig.Empty() {
		return errors.New("arm: missing runner config")
	}
	if !imageRe.MatchString(a.Image) {
		return errors.New("arm: image must be pinned by digest")
	}
	if a.VCPU <= 0 || a.MemoryMB <= 0 || a.PidsLimit <= 0 {
		return errors.New("arm: slot limits are required")
	}
	s.resetMu.Lock()
	defer s.resetMu.Unlock()
	if err := s.cfg.Preflight(); err != nil {
		return fmt.Errorf("arm refused: %w", err)
	}
	s.mu.Lock()
	if s.dirty != "" {
		err := s.dirty
		s.mu.Unlock()
		return fmt.Errorf("arm refused: %s", err)
	}
	if _, ok := s.slots[a.SlotID]; ok {
		s.mu.Unlock()
		return errors.New("arm: slot already exists")
	}
	if len(s.slots) >= s.cfg.MaxSlots {
		s.mu.Unlock()
		return fmt.Errorf("arm: supervisor slot cap (%d) reached", s.cfg.MaxSlots)
	}
	spec := SlotSpec{
		ID:           a.SlotID,
		Image:        a.Image,
		Budget:       SlotBudget{VCPU: a.VCPU, MemoryMB: a.MemoryMB, PidsLimit: a.PidsLimit},
		SlotDir:      filepath.Join(s.cfg.SlotsRoot, a.SlotID),
		EngineSocket: s.cfg.EngineSocket,
	}
	sl := &slot{
		spec: spec,
		status: SlotStatus{
			ID: a.SlotID, State: SlotStarting, Kind: SlotKindWarm,
			RunnerID: a.RunnerID, RunnerName: a.RunnerName,
			Labels: append([]string(nil), a.Labels...),
			VCPU:   a.VCPU, MemoryMB: a.MemoryMB, PolicyHash: a.PolicyHash,
			ArmedAt: s.cfg.Now().UTC(),
		},
		done: make(chan struct{}),
	}
	s.slots[a.SlotID] = sl
	s.mu.Unlock()

	fail := func(err error) error {
		s.mu.Lock()
		delete(s.slots, a.SlotID)
		s.mu.Unlock()
		s.removeSlotDir(context.Background(), spec.SlotDir)
		close(sl.done)
		return err
	}
	if err := prepareSlotDir(spec, s.cfg.SlotUID, s.cfg.SlotGID); err != nil {
		return fail(fmt.Errorf("arm: prepare slot dir: %w", err))
	}
	proc, err := s.cfg.Engine.Start(s.ctx, BuildRunArgs(spec))
	if err != nil {
		return fail(fmt.Errorf("arm: start slot: %w", err))
	}
	in := proc.Stdin()
	_, werr := io.WriteString(in, a.JITConfig.Reveal()+"\n")
	cerr := in.Close()
	if werr != nil || cerr != nil {
		_ = s.cfg.Engine.Run(context.Background(), "rm", "--force", ContainerName(spec.ID))
		_ = proc.Wait()
		return fail(errors.New("arm: hand the runner config to the slot failed"))
	}
	s.wg.Add(1)
	go s.watch(sl, proc)
	s.cfg.Log("ci-runner: armed slot %s (%d vCPU, %d MiB)", spec.ID, a.VCPU, a.MemoryMB)
	return nil
}

func prepareSlotDir(spec SlotSpec, uid, gid int) error {
	for _, d := range []string{spec.SlotDir, spec.WorkDir(), spec.FactsDir(), spec.HooksDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	hook := filepath.Join(spec.HooksDir(), jobStartedHook)
	if err := os.WriteFile(hook, []byte(JobStartedHookScript), 0o500); err != nil {
		return err
	}
	if err := os.Chmod(hook, 0o500); err != nil {
		return err
	}
	if uid > 0 {
		if err := os.Chown(hook, uid, gid); err != nil {
			return err
		}
		// Make the slot parent writable last. Before this point the job UID
		// cannot swap any path while the privileged supervisor creates files.
		for _, d := range []string{spec.WorkDir(), spec.FactsDir(), spec.HooksDir(), spec.SlotDir} {
			if err := os.Chown(d, uid, gid); err != nil {
				return err
			}
		}
	}
	return nil
}

// watch follows one slot from start to removal.
func (s *Supervisor) watch(sl *slot, proc SlotProc) {
	defer s.wg.Done()
	sc := bufio.NewScanner(proc.Output())
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		ev, ok := parseRunnerLine(sc.Text())
		if !ok {
			continue
		}
		now := s.cfg.Now().UTC()
		s.mu.Lock()
		switch {
		case ev.listening && sl.status.State == SlotStarting:
			sl.status.State = SlotIdle
		case ev.started && sl.status.StartedAt == nil:
			sl.status.StartedAt = &now
			sl.status.JobName = ev.jobName
			if sl.status.State != SlotDraining {
				sl.status.State = SlotBusy
			}
		case ev.completed && !sl.completed:
			sl.completed = true
			sl.conclusion = ev.conclusion
			sl.finishedAt = now
		}
		s.mu.Unlock()
	}
	// Drain anything the scanner refused (an over-long line) so the engine
	// never blocks on a full pipe.
	_, _ = io.Copy(io.Discard, proc.Output())
	_ = proc.Wait()
	s.finish(sl)
}

func (s *Supervisor) finish(sl *slot) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s.mu.Lock()
	if sl.drainTimer != nil {
		sl.drainTimer.Stop()
	}
	sl.finishing = true
	started := sl.status.StartedAt
	s.mu.Unlock()
	var facts hookFacts
	if started != nil {
		facts = readHookFacts(s.cfg.SlotsRoot, sl.spec.ID)
	}
	if s.cfg.Reset != nil {
		if err := s.reset(ctx); err != nil {
			s.cfg.Log("ci-runner: job account reset failed: %v", err)
		}
	} else {
		_ = s.cfg.Engine.Run(ctx, "rm", "--force", "--ignore", ContainerName(sl.spec.ID))
		s.removeSlotDir(ctx, sl.spec.SlotDir)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if started != nil {
		finished := sl.finishedAt
		conclusion := sl.conclusion
		if !sl.completed {
			finished = s.cfg.Now().UTC()
			conclusion = ConclusionLost
		}
		osName, arch := s.cfg.OS, s.cfg.Arch
		if facts.OS != "" {
			osName = facts.OS
		}
		if facts.Arch != "" {
			arch = facts.Arch
		}
		s.seq++
		s.jobs = append(s.jobs, JobFacts{
			Seq:      s.seq,
			RunnerID: sl.status.RunnerID, RunnerName: sl.status.RunnerName,
			Repo: facts.Repo, WorkflowRunID: facts.WorkflowRunID, RunAttempt: facts.RunAttempt,
			Job: facts.Job, JobName: sl.status.JobName,
			Labels: sl.status.Labels, OS: osName, Arch: arch,
			SlotVCPU: sl.status.VCPU, SlotMemoryMB: sl.status.MemoryMB, SlotKind: sl.status.Kind,
			StartedAt: *started, FinishedAt: finished, Conclusion: conclusion,
		})
		if len(s.jobs) > maxRetainedJobs {
			s.jobs = append([]JobFacts(nil), s.jobs[len(s.jobs)-maxRetainedJobs:]...)
		}
		s.cfg.Log("ci-runner: slot %s finished a job (%s)", sl.spec.ID, conclusion)
	} else {
		s.cfg.Log("ci-runner: slot %s ended without a job", sl.spec.ID)
		if !sl.retiring {
			s.seq++
			s.fails = append(s.fails, SlotFailure{Seq: s.seq, SlotID: sl.spec.ID, RunnerID: sl.status.RunnerID, At: s.cfg.Now().UTC()})
			if len(s.fails) > maxRetainedJobs {
				s.fails = append([]SlotFailure(nil), s.fails[len(s.fails)-maxRetainedJobs:]...)
			}
		}
	}
	delete(s.slots, sl.spec.ID)
	close(sl.done)
}

// reset is serialized with other resets. A failed reset leaves a visible
// unreconciled slot and blocks every future arm, including JIT minting.
func (s *Supervisor) reset(ctx context.Context) error {
	s.resetMu.Lock()
	defer s.resetMu.Unlock()
	return s.resetLocked(ctx)
}

// ResetFailedReason prefixes the not-ready reason of a supervisor whose job
// account reset failed. A controller with a Reimage hook replaces the whole
// runtime when it sees it.
const ResetFailedReason = "job account reset failed"

func (s *Supervisor) resetLocked(ctx context.Context) error {
	s.mu.Lock()
	s.dirty = "job account reset in progress"
	s.mu.Unlock()
	err := s.cfg.Reset(ctx)
	s.mu.Lock()
	if err != nil {
		s.dirty = ResetFailedReason + ": " + err.Error()
	} else {
		s.dirty = ""
	}
	s.mu.Unlock()
	return err
}

// readHookFacts anchors the entire path beneath the root-owned slots root.
// The job may replace any child path but cannot point a privileged read
// outside that root.
func readHookFacts(slotsRoot, slotID string) hookFacts {
	if !ValidSlotID(slotID) {
		return hookFacts{}
	}
	root, err := os.OpenRoot(slotsRoot)
	if err != nil {
		return hookFacts{}
	}
	defer root.Close()
	// A job owns this path and may replace the file with a FIFO. Never block
	// before the account reset can stop detached containers.
	f, err := root.OpenFile(filepath.Join(slotID, "facts", factsFile), os.O_RDONLY|hookFactsNonblockFlag(), 0)
	if err != nil {
		return hookFacts{}
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return hookFacts{}
	}
	return parseHookFacts(f)
}

// removeSlotDir deletes a slot directory. Files a job wrote as another user
// inside the slot's user namespace are not removable by the CI account
// directly, so removal runs inside that namespace first.
func (s *Supervisor) removeSlotDir(ctx context.Context, dir string) {
	if filepath.Dir(dir) != filepath.Clean(s.cfg.SlotsRoot) || !ValidSlotID(filepath.Base(dir)) {
		return
	}
	if err := s.cfg.Engine.Run(ctx, "unshare", "rm", "-rf", "--", dir); err != nil {
		s.cfg.Log("ci-runner: namespaced removal of a slot dir failed: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		s.cfg.Log("ci-runner: could not remove slot dir %s: %v", filepath.Base(dir), err)
	}
}

// retire stops one slot. An idle slot stops now. A busy slot is left to
// finish its job; with a drain deadline it is stopped when the deadline
// passes. Either way the slot is never re-armed: it is ephemeral.
func (s *Supervisor) retire(id string, drain time.Duration) error {
	s.mu.Lock()
	sl, ok := s.slots[id]
	if !ok {
		s.mu.Unlock()
		return nil
	}
	if sl.finishing {
		s.mu.Unlock()
		return nil
	}
	busy := sl.status.StartedAt != nil
	if busy {
		sl.status.State = SlotDraining
		if drain > 0 && sl.drainTimer == nil {
			// The job owns Podman's configuration and can stall a stop command.
			// The deadline must go straight to the root-owned account reset.
			sl.drainTimer = time.AfterFunc(drain, func() { s.forceResetSlot(id) })
		}
		s.mu.Unlock()
		return nil
	}
	sl.retiring = true
	s.mu.Unlock()
	go s.stopSlot(id, s.cfg.StopTimeout)
	return nil
}

func (s *Supervisor) retireAll(drain time.Duration) {
	s.mu.Lock()
	ids := make([]string, 0, len(s.slots))
	for id := range s.slots {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		_ = s.retire(id, drain)
	}
}

func (s *Supervisor) stopSlot(id string, grace time.Duration) {
	s.mu.Lock()
	sl := s.slots[id]
	s.mu.Unlock()
	if sl == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace+5*time.Second)
	defer cancel()
	secs := int(grace / time.Second)
	if secs < 1 {
		secs = 1
	}
	if err := s.cfg.Engine.Run(ctx, "stop", "--ignore", "--time", fmt.Sprint(secs), ContainerName(id)); err != nil {
		s.cfg.Log("ci-runner: stop slot %s: %v", id, err)
		if s.cfg.Reset == nil {
			_ = s.cfg.Engine.Run(ctx, "rm", "--force", "--ignore", ContainerName(id))
		}
	}
	if s.cfg.Reset == nil {
		return
	}
	// A job may redirect its writable Podman configuration so stop and rm
	// cannot reach the attached slot. Do not rely on either to enforce the
	// deadline: the root-owned reset kills the entire job account.
	select {
	case <-sl.done:
		return
	case <-time.After(2 * time.Second):
	}
	s.forceResetSlot(id)
}

// forceResetSlot retries until the account is clean or the slot finishes.
// A failed reset leaves the supervisor unready, and the slot remains attached
// while the next attempt is pending.
func (s *Supervisor) forceResetSlot(id string) {
	s.mu.Lock()
	sl := s.slots[id]
	s.mu.Unlock()
	if sl == nil || s.cfg.Reset == nil {
		return
	}
	for {
		select {
		case <-sl.done:
			return
		default:
		}
		resetCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		err := s.reset(resetCtx)
		cancel()
		if err == nil {
			return
		}
		s.cfg.Log("ci-runner: forced account reset for slot %s failed, retrying: %v", id, err)
		select {
		case <-sl.done:
			return
		case <-s.ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// Shutdown stops every slot and waits for their cleanup.
func (s *Supervisor) Shutdown(timeout time.Duration) {
	s.mu.Lock()
	ids := make([]string, 0, len(s.slots))
	for id := range s.slots {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		go s.stopSlot(id, 5*time.Second)
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(timeout):
	}
	s.stop()
}
