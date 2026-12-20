package cirunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const sentinelJIT = "SENTINEL-JIT-7f3a-never-on-disk"

func newTestSupervisor(t *testing.T, eng Engine, preflight func() error) *Supervisor {
	t.Helper()
	if preflight == nil {
		preflight = func() error { return nil }
	}
	s, err := NewSupervisor(SupervisorConfig{
		Engine: eng, SlotsRoot: t.TempDir(), EngineSocket: "/run/user/990/podman/podman.sock",
		MaxSlots: 2, Preflight: preflight, OS: "Linux", Arch: "X64",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Shutdown(0) })
	return s
}

func armReq(id string) *ArmRequest {
	return &ArmRequest{
		SlotID: id, Image: DefaultRunnerImage, VCPU: 2, MemoryMB: 6144, PidsLimit: 4096,
		RunnerID: 42, RunnerName: "citadel-node-" + id, Labels: []string{"arc-runner-set", "site-home", "citadel"},
		PolicyHash: "h1", JITConfig: NewSecret(sentinelJIT),
	}
}

func assertNoSentinelOnDisk(t *testing.T, root string) {
	t.Helper()
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), sentinelJIT) {
			t.Fatalf("runner config written to disk at %s", path)
		}
		return nil
	})
}

func TestSupervisorSlotLifecycleAndJobFacts(t *testing.T) {
	eng := newFakeEngine()
	s := newTestSupervisor(t, eng, nil)
	resp := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq("slot01")})
	if !resp.OK {
		t.Fatalf("arm: %s", resp.Error)
	}
	p := eng.proc("slot01")
	if p == nil {
		t.Fatal("no slot process started")
	}
	// The JIT config reached the slot on stdin only, and stdin was closed.
	if got := p.stdin.String(); got != sentinelJIT+"\n" {
		t.Fatalf("stdin got %q", got)
	}
	for _, args := range eng.starts {
		if strings.Contains(strings.Join(args, " "), sentinelJIT) {
			t.Fatal("runner config leaked into argv")
		}
	}
	assertNoSentinelOnDisk(t, s.cfg.SlotsRoot)
	hook, err := os.ReadFile(filepath.Join(s.cfg.SlotsRoot, "slot01", "hooks", jobStartedHook))
	if err != nil || string(hook) != JobStartedHookScript {
		t.Fatalf("hook not installed: %v", err)
	}

	p.say("2026-12-19 10:00:00Z: Listening for Jobs")
	waitFor(t, "idle", func() bool { st := s.Status(0); return len(st.Slots) == 1 && st.Slots[0].State == SlotIdle })
	p.say("2026-12-19 10:00:05Z: Running job: Integration Tests")
	waitFor(t, "busy", func() bool { st := s.Status(0); return len(st.Slots) == 1 && st.Slots[0].State == SlotBusy })
	facts := "repo=aceteam-ai/aceteam\nworkflow_run_id=777\nrun_attempt=1\njob=integration-tests\nrunner_os=Linux\nrunner_arch=X64\n"
	if err := os.WriteFile(filepath.Join(s.cfg.SlotsRoot, "slot01", "facts", factsFile), []byte(facts), 0o600); err != nil {
		t.Fatal(err)
	}
	p.say("2026-12-19 10:03:00Z: Job Integration Tests completed with result: Succeeded")
	p.exitNow()
	waitFor(t, "slot removal", func() bool { return len(s.Status(0).Slots) == 0 })

	st := s.Status(0)
	if len(st.Jobs) != 1 {
		t.Fatalf("want one job fact, got %+v", st.Jobs)
	}
	j := st.Jobs[0]
	if j.Repo != "aceteam-ai/aceteam" || j.WorkflowRunID != 777 || j.Job != "integration-tests" ||
		j.RunnerName != "citadel-node-slot01" || j.RunnerID != 42 || j.Conclusion != ConclusionSuccess ||
		j.SlotVCPU != 2 || j.SlotMemoryMB != 6144 || j.SlotKind != SlotKindWarm || j.OS != "Linux" || j.Arch != "X64" ||
		j.JobName != "Integration Tests" || len(j.Labels) != 3 || j.StartedAt.IsZero() || j.FinishedAt.IsZero() {
		t.Fatalf("job facts: %+v", j)
	}
	// The per-slot work volume goes with the container.
	if _, err := os.Stat(filepath.Join(s.cfg.SlotsRoot, "slot01")); !os.IsNotExist(err) {
		t.Fatalf("slot dir not removed: %v", err)
	}
	if !eng.ranWith("rm", "--force", "--ignore", ContainerName("slot01")) {
		t.Fatal("slot container not force-removed")
	}
	if !eng.ranWith("unshare", "rm", "-rf", "--") {
		t.Fatal("slot dir not removed inside the user namespace")
	}
	if got := s.Status(1).Jobs; len(got) != 0 {
		t.Fatalf("since-seq filter: %+v", got)
	}
}

func TestSupervisorFailsClosed(t *testing.T) {
	eng := newFakeEngine()
	s := newTestSupervisor(t, eng, func() error { return errors.New("cgroup delegation missing memory") })
	resp := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq("slot01")})
	if resp.OK || !strings.Contains(resp.Error, "cgroup delegation") {
		t.Fatalf("arm must be refused when preflight fails: %+v", resp)
	}
	if len(eng.starts) != 0 {
		t.Fatal("no container may start when preflight fails")
	}
	if resp.Status == nil || resp.Status.Ready || resp.Status.NotReadyReason == "" {
		t.Fatalf("status must report not ready: %+v", resp.Status)
	}
}

func TestSupervisorRejectsBadArm(t *testing.T) {
	eng := newFakeEngine()
	s := newTestSupervisor(t, eng, nil)
	cases := map[string]*ArmRequest{
		"bad id":       func() *ArmRequest { a := armReq("x"); a.SlotID = "../etc"; return a }(),
		"no config":    func() *ArmRequest { a := armReq("slot01"); a.JITConfig = Secret{}; return a }(),
		"tag image":    func() *ArmRequest { a := armReq("slot01"); a.Image = "ghcr.io/actions/actions-runner:latest"; return a }(),
		"no limits":    func() *ArmRequest { a := armReq("slot01"); a.MemoryMB = 0; return a }(),
		"missing body": nil,
	}
	for name, a := range cases {
		if resp := s.Handle(context.Background(), Request{Op: OpArm, Arm: a}); resp.OK {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(eng.starts) != 0 {
		t.Fatal("a rejected arm started a container")
	}
}

func TestSupervisorSlotCapAndDuplicate(t *testing.T) {
	eng := newFakeEngine()
	s := newTestSupervisor(t, eng, nil)
	for _, id := range []string{"slot01", "slot02"} {
		if r := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq(id)}); !r.OK {
			t.Fatal(r.Error)
		}
	}
	if r := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq("slot01")}); r.OK {
		t.Fatal("duplicate slot accepted")
	}
	if r := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq("slot03")}); r.OK || !strings.Contains(r.Error, "cap") {
		t.Fatalf("slot cap not enforced: %+v", r)
	}
}

func TestSupervisorRetireIdleStopsAndBusyDrains(t *testing.T) {
	eng := newFakeEngine()
	s := newTestSupervisor(t, eng, nil)
	for _, id := range []string{"slot01", "slot02"} {
		if r := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq(id)}); !r.OK {
			t.Fatal(r.Error)
		}
	}
	busy := eng.proc("slot02")
	busy.say("2026-12-19 10:00:05Z: Running job: build")
	waitFor(t, "busy", func() bool {
		for _, sl := range s.Status(0).Slots {
			if sl.ID == "slot02" && sl.State == SlotBusy {
				return true
			}
		}
		return false
	})
	s.Handle(context.Background(), Request{Op: OpRetireAll})
	// The idle slot is stopped; the busy one keeps its job, now draining.
	waitFor(t, "idle slot removed", func() bool { return len(s.Status(0).Slots) == 1 })
	st := s.Status(0)
	if st.Slots[0].ID != "slot02" || st.Slots[0].State != SlotDraining {
		t.Fatalf("busy slot must drain, got %+v", st.Slots)
	}
	// It ends without a result line: the job was lost.
	busy.exitNow()
	waitFor(t, "busy slot removed", func() bool { return len(s.Status(0).Slots) == 0 })
	if j := s.Status(0).Jobs; len(j) != 1 || j[0].Conclusion != ConclusionLost {
		t.Fatalf("want a runner_lost job fact, got %+v", j)
	}
}

func TestSupervisorSweepRemovesLeftovers(t *testing.T) {
	eng := newFakeEngine()
	s := newTestSupervisor(t, eng, nil)
	left := filepath.Join(s.cfg.SlotsRoot, "deadbeef")
	if err := os.MkdirAll(filepath.Join(left, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(s.cfg.SlotsRoot, "Not-A-Slot")
	_ = os.MkdirAll(keep, 0o700)
	if err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatal("leftover slot dir survived the sweep")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("sweep removed a directory that is not a slot")
	}
	if !eng.ranWith("rm", "--force", "--filter", "label="+ContainerLabel) {
		t.Fatal("sweep did not remove labelled slot containers")
	}
}

func TestSupervisorResetRemovesDetachedJobBeforeNextMint(t *testing.T) {
	eng := newFakeEngine()
	var detached atomic.Bool
	var resets atomic.Int32
	s, err := NewSupervisor(SupervisorConfig{
		Engine: eng, SlotsRoot: t.TempDir(), EngineSocket: "/run/user/990/podman/podman.sock",
		MaxSlots: 1, Preflight: func() error { return nil },
		Reset: func(context.Context) error { resets.Add(1); detached.Store(false); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Shutdown(0) })
	if err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if resets.Load() != 1 {
		t.Fatalf("start reset count = %d", resets.Load())
	}
	if r := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq("slot01")}); !r.OK {
		t.Fatal(r.Error)
	}
	detached.Store(true) // Job used its engine socket to detach another container.
	eng.proc("slot01").exitNow()
	waitFor(t, "complete account reset", func() bool { return len(s.Status(0).Slots) == 0 })
	if detached.Load() || resets.Load() != 2 {
		t.Fatalf("detached job survived reset: detached=%v resets=%d", detached.Load(), resets.Load())
	}
	if r := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq("slot02")}); !r.OK {
		t.Fatal(r.Error)
	}
}

func TestSupervisorDisableResetsAndKeepsDirtySlotVisible(t *testing.T) {
	eng := newFakeEngine()
	resetErr := errors.New("cleanup failed")
	s, err := NewSupervisor(SupervisorConfig{
		Engine: eng, SlotsRoot: t.TempDir(), EngineSocket: "/run/user/990/podman/podman.sock",
		MaxSlots: 1, Preflight: func() error { return nil },
		Reset: func(context.Context) error { return resetErr },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Shutdown(0) })
	r := s.Handle(context.Background(), Request{Op: OpRetireAll})
	if r.OK || r.Status == nil || r.Status.Ready || len(r.Status.Slots) == 0 {
		t.Fatalf("disable hid a failed reset: %+v", r)
	}
	if r := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq("slot01")}); r.OK {
		t.Fatal("new JIT was accepted after dirty reset")
	}
}

func TestSupervisorDeadlineResetsWhenJobBlocksPodmanStop(t *testing.T) {
	eng := newFakeEngine()
	eng.stopBlock = make(chan struct{})
	var resets atomic.Int32
	s, err := NewSupervisor(SupervisorConfig{
		Engine: eng, SlotsRoot: t.TempDir(), EngineSocket: "/run/user/990/podman/podman.sock",
		MaxSlots: 1, Preflight: func() error { return nil },
		Reset: func(context.Context) error {
			resets.Add(1)
			eng.proc("slot01").exitNow() // The root account kill ends the attached process.
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Shutdown(0) })
	if r := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq("slot01")}); !r.OK {
		t.Fatal(r.Error)
	}
	eng.proc("slot01").say("2026-12-19 10:00:05Z: Running job: Integration Tests")
	waitFor(t, "busy slot", func() bool { st := s.Status(0); return len(st.Slots) == 1 && st.Slots[0].State == SlotBusy })
	if r := s.Handle(context.Background(), Request{Op: OpRetire, SlotID: "slot01", DrainDeadlineSeconds: 1}); !r.OK {
		t.Fatal(r.Error)
	}
	waitFor(t, "forced root reset", func() bool { return resets.Load() > 0 && len(s.Status(0).Slots) == 0 })
	if eng.ranWith("stop") {
		t.Fatal("deadline waited for job-controlled Podman stop")
	}
	if eng.ranWith("rm", "--force", "--ignore", ContainerName("slot01")) {
		t.Fatal("deadline must not trust job-controlled Podman rm")
	}
}

func TestSupervisorDeadlineRetriesFailedReset(t *testing.T) {
	eng := newFakeEngine()
	var resets atomic.Int32
	s, err := NewSupervisor(SupervisorConfig{
		Engine: eng, SlotsRoot: t.TempDir(), EngineSocket: "/run/user/990/podman/podman.sock",
		MaxSlots: 1, Preflight: func() error { return nil },
		Reset: func(context.Context) error {
			if resets.Add(1) == 1 {
				return errors.New("transient reset failure")
			}
			eng.proc("slot01").exitNow()
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Shutdown(0) })
	if r := s.Handle(context.Background(), Request{Op: OpArm, Arm: armReq("slot01")}); !r.OK {
		t.Fatal(r.Error)
	}
	eng.proc("slot01").say("2026-12-19 10:00:05Z: Running job: Integration Tests")
	waitFor(t, "busy slot", func() bool { st := s.Status(0); return len(st.Slots) == 1 && st.Slots[0].State == SlotBusy })
	if r := s.Handle(context.Background(), Request{Op: OpRetire, SlotID: "slot01", DrainDeadlineSeconds: 1}); !r.OK {
		t.Fatal(r.Error)
	}
	waitFor(t, "failed reset stays visible", func() bool { st := s.Status(0); return resets.Load() == 1 && !st.Ready && len(st.Slots) > 0 })
	waitFor(t, "reset retried and slot cleared", func() bool { st := s.Status(0); return resets.Load() >= 2 && st.Ready && len(st.Slots) == 0 })
}
