package declaredsession

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Headless mode (#1180) shares the holder; these fixtures pin only what the
// mode changes. Every child here is an injected fake.

func headlessFixture() (*holder, *fakeRecords) {
	h, records := holderFixture()
	h.declaration.Mode = "headless"
	h.declaration.Restart.Policy = "always"
	return h, records
}

func activeTerminal(h *holder) {
	h.child = newFakeChild()
	h.terminal = &terminalIO{queue: make(chan inputOperation, viewerQueueSize), done: make(chan struct{}), generation: h.state.ChildGeneration}
}

func TestHeadlessModeIsLaunchableOnlyOnTheHostBackend(t *testing.T) {
	d := defaultDeclaration()
	if !launchableMode(d) {
		t.Fatal("interactive no longer launchable")
	}
	d.Mode = "headless"
	if !launchableMode(d) {
		t.Fatal("host headless refused")
	}
	d.Runtime = &RuntimeSpec{Kind: RuntimeContainer}
	if launchableMode(d) {
		t.Fatal("container headless launchable")
	}
	d.Runtime, d.Mode = nil, "batch"
	if launchableMode(d) {
		t.Fatal("unknown mode launchable")
	}
}

func TestHeadlessSpawnerIsPipesAndInteractiveStaysPTY(t *testing.T) {
	d := defaultDeclaration()
	if reflect.ValueOf(spawnerFor(d)).Pointer() != reflect.ValueOf(spawnTerminal).Pointer() {
		t.Fatal("interactive declaration no longer spawns a PTY")
	}
	d.Mode = "headless"
	if reflect.ValueOf(spawnerFor(d)).Pointer() != reflect.ValueOf(spawnHeadless).Pointer() {
		t.Fatal("headless declaration does not spawn pipes")
	}
}

func TestHeadlessReconcileEnsuresLikeInteractive(t *testing.T) {
	for _, mode := range []string{"interactive", "headless"} {
		d := defaultDeclaration()
		d.Mode = mode
		if got := reconcileActionFor(d, ManagedStatus{Classification: "not_started"}, nil); got != actionEnsure {
			t.Fatalf("%s: missing holder not ensured (%v)", mode, got)
		}
		if got := reconcileActionFor(d, ManagedStatus{Classification: "stopped", StopMarker: true}, nil); got != actionNone {
			t.Fatalf("%s: stop marker overridden (%v)", mode, got)
		}
	}
}

func TestHeadlessBuildSpawnIsAccepted(t *testing.T) {
	d := defaultDeclaration()
	d.Name, d.Harness, d.Mode, d.Cwd = "loop", "other", "headless", "/"
	d.Command = []string{"/bin/sh", "-c", "true"}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	d.Revision = digest(raw)
	store := &Store{uid: 1000} // pure BuildSpawn inputs; no storage operations
	owner := OwnerContext{UID: 1000, Name: "test", Home: "/home/test", Hostname: "node"}
	spec, err := store.BuildSpawn(d, false, owner, map[string]string{"PATH": "/bin"})
	if err != nil || len(spec.Argv) == 0 || spec.Argv[0] != "/bin/sh" {
		t.Fatalf("headless declaration not spawnable: %v %v", err, spec.Argv)
	}
	d.Mode = "batch"
	if _, err := store.BuildSpawn(d, false, owner, map[string]string{"PATH": "/bin"}); !errors.Is(err, ErrUnsupported) {
		t.Fatal("unknown mode accepted")
	}
}

func TestHeadlessClaudeLoopIsNeverResumeManaged(t *testing.T) {
	d := defaultDeclaration()
	// An argv the interactive planner would manage. (A literal -p is already
	// left alone; the mode rule must hold for any argv a loop declares.)
	d.Harness, d.Command = resumeHarnessClaude, []string{"claude", "--model", "sonnet"}
	if _, managed := claudeManaged(d); !managed {
		t.Fatal("fixture: interactive claude should be node-managed")
	}
	d.Mode = "headless"
	if _, managed := claudeManaged(d); managed {
		t.Fatal("headless claude -p loop would gain a resume id")
	}
	plan, managed, err := planClaudeResume(d, resumeInputs{newID: newResumeID, now: time.Now(), transcript: func(string) bool { return false }})
	if err != nil || managed || plan.argv != nil {
		t.Fatal("headless argv rewritten by the resume planner")
	}
}

func TestHeadlessViewerIsReadonlyEvenWhenPolicyAndRequestAllowInput(t *testing.T) {
	h, _ := headlessFixture()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.ctx = ctx
	activeTerminal(h)
	h.publishOutput([]byte("iteration 1\n"))
	viewer := testViewer("local", false)
	attach := frame("attach")
	attach.Incarnation, attach.Cols, attach.Rows, attach.TakeControl = h.state.Incarnation, 100, 40, true
	reply := h.attach(holderRequest{viewer: viewer, frame: attach})
	if reply.err != nil || !reply.frame.ReadOnly || !viewer.ceiling || h.controlPending || h.controller != "" {
		t.Fatalf("headless viewer granted control: %+v ceiling=%v", reply, viewer.ceiling)
	}
	if len(reply.replay) != 1 || string(reply.replay[0].data) != "iteration 1\n" {
		t.Fatal("headless attach did not return the retained replay")
	}
	for _, op := range []string{"input", "resize", "take_control"} {
		f := frame(op)
		f.Data, f.Cols, f.Rows = []byte("typed"), 90, 30
		h.controller = viewer.id // corrupted bookkeeping is not authority
		if got := h.viewerOperation(holderRequest{viewer: viewer, frame: f}); !errors.Is(got.err, ErrRole) {
			t.Fatalf("headless %s accepted", op)
		}
		if len(h.terminal.queue) != 0 || h.controlPending {
			t.Fatalf("headless %s reached the child", op)
		}
	}
	h.controller = ""
	h.controlPending = true
	h.acceptControl(controlReady{viewer: viewer.id, epoch: h.epoch, generation: h.state.ChildGeneration, ok: true})
	if h.controller != "" {
		t.Fatal("headless viewer accepted a control barrier")
	}
	// Live output still reaches the read-only viewer after the replay.
	for len(viewer.queue) > 0 {
		<-viewer.queue
	}
	h.publishOutput([]byte("iteration 2\n"))
	if f := <-viewer.queue; f.Op != "output" || string(f.Data) != "iteration 2\n" {
		t.Fatalf("live tail missing: %+v", f)
	}
}

func TestHeadlessSlowViewerNeverBlocksOutput(t *testing.T) {
	h, _ := headlessFixture()
	activeTerminal(h)
	slow, fast := testViewer("slow", true), testViewer("fast", true)
	slow.queue = make(chan wireFrame, 1)
	h.viewers[slow.id], h.viewers[fast.id] = slow, fast
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 8; i++ {
			h.publishOutput([]byte(strings.Repeat("x", 16)))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled viewer blocked the harness output path")
	}
	if h.viewers[slow.id] != nil || h.viewers[fast.id] != fast || len(fast.queue) != 8 {
		t.Fatal("slow viewer kept, or the other viewer lost output")
	}
}

// Restart policy for a headless loop is the shared one; pin both exits for
// each policy so a mode-specific branch cannot drift silently.
func TestHeadlessRestartPolicyCleanAndFailingExits(t *testing.T) {
	cases := []struct {
		policy  string
		code    int
		phase   string
		marker  bool
		respawn bool
	}{
		{"always", 0, "restart_wait", false, true},
		{"always", 1, "restart_wait", false, true},
		{"on-failure", 0, "stopped_clean", true, false},
		{"on-failure", 1, "restart_wait", false, true},
		{"never", 0, "stopped", true, false},
		{"never", 1, "stopped", true, false},
	}
	for _, c := range cases {
		h, records := headlessFixture()
		h.declaration.Restart.Policy = c.policy
		h.store = fakeConfiguration{snapshot: Snapshot{Sessions: []Declaration{h.declaration}}}
		h.readEOF, h.spawnAt = true, time.Now()
		stopped := h.finishCleanup(cleanupResult{exit: Exit{Code: c.code}})
		if stopped == c.respawn || h.state.Phase != c.phase || (records.marker != nil) != c.marker || h.nextSpawn.IsZero() == c.respawn {
			t.Fatalf("%s exit %d: stopped=%v phase=%s marker=%v", c.policy, c.code, stopped, h.state.Phase, records.marker != nil)
		}
	}
}

func TestHeadlessFailingLoopReachesCrashloopWithBoundedBackoff(t *testing.T) {
	h, _ := headlessFixture()
	h.declaration.Restart = RestartPolicy{Policy: "always", MinSeconds: 1, MaxSeconds: 8, ResetAfter: 600}
	for i := 0; i < 6; i++ {
		h.readEOF, h.spawnAt = true, time.Now()
		h.finishCleanup(cleanupResult{exit: Exit{Code: 3}})
		if h.backoff > 8*time.Second || time.Until(h.nextSpawn) > 8*time.Second {
			t.Fatalf("backoff %v exceeds the maximum", h.backoff)
		}
	}
	if h.state.Phase != "crashloop" || h.state.RestartCount != 6 || h.backoff != 8*time.Second {
		t.Fatalf("phase=%s restarts=%d backoff=%v", h.state.Phase, h.state.RestartCount, h.backoff)
	}
}
