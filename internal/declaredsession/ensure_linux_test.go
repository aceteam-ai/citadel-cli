//go:build linux

package declaredsession

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/procscope"
)

const hostYAML = "sessions:\n  - name: fixture\n    harness: other\n    command: [/bin/sh]\n    cwd: /tmp\n"

// fakeHost is one machine: live holder births by PID, their scope, and a launch
// that publishes the running record a real holder would.
type fakeHost struct {
	t        *testing.T
	mu       sync.Mutex
	manager  *Manager
	session  *SessionStore
	boot     string
	nextPID  int
	live     *State // the running holder, nil when none
	scope    *procscope.Observation
	socket   bool
	launches int
	restarts []bool
	stops    int
	launch   func() (int, error)
}

func newFakeHost(t *testing.T, yaml string) *fakeHost {
	store, session := fixtureStore(t)
	h := &fakeHost{t: t, session: session, boot: "boot-1", nextPID: 100}
	h.config(store, yaml)
	h.manager = &Manager{store: store, executable: "/fixture/citadel", version: "v1", ops: managerOps{
		inspect: func(context.Context, string) (procscope.Observation, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.scope == nil {
				return procscope.Observation{}, nil
			}
			return *h.scope, nil
		},
		process: func(pid int) (procscope.ProcessIdentity, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.live == nil || h.live.Holder.PID != pid {
				return procscope.ProcessIdentity{}, procscope.ErrProcessGone
			}
			return processToScope(h.live.Holder), nil
		},
		socket: func(*SessionStore) (managerSocket, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return managerSocket{Present: h.socket}, nil
		},
		removeSocket: func(*SessionStore, managerSocket) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.socket = false
			return nil
		},
		dial: func(context.Context, *SessionStore) (managerPeer, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.live == nil {
				return nil, ErrPeer
			}
			s := *h.live
			hello := Hello{ProtocolVersion: s.ProtocolVersion, BinaryVersion: s.BinaryVersion, Name: s.Name, Incarnation: s.Incarnation, Holder: s.Holder, Scope: s.Scope, DeclarationRevision: s.DeclarationRevision, Phase: s.Phase}
			return &fakeManagerPeer{hello: hello, state: s, onStop: func() error { h.end("stopped"); return nil }}, nil
		},
		stop: func(context.Context, procscope.ScopeIdentity, procscope.ProcessIdentity) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.stops++
			h.scope = nil
			return nil
		},
		launch: func(_ context.Context, _, _, _, _, _ string, restart bool) (int, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.launches++
			h.restarts = append(h.restarts, restart)
			if h.launch != nil {
				return h.launch()
			}
			if h.live != nil || h.scope != nil {
				t.Error("duplicate holder launched")
			}
			state, _, err := session.ReadState()
			if err != nil {
				t.Error(err)
			}
			h.nextPID++
			state.Holder = ProcessIdentity{PID: h.nextPID, StartTicks: uint64(h.nextPID), UID: 1000, BootID: h.boot}
			state.Scope.InvocationID, state.Scope.ControlGroup = strings.Repeat("1", 32), "/user.slice/citadel-sess-fixture.scope"
			state.Phase, state.ChildGeneration, state.StartedAt = "running", 1, time.Now()
			if err := session.WriteState(state); err != nil {
				t.Error(err)
			}
			h.live, h.socket = &state, true
			h.scope = &procscope.Observation{Scope: scopeFromState(state), Active: true, Members: []procscope.ProcessIdentity{processToScope(state.Holder)}}
			return state.Holder.PID, nil
		},
	}}
	return h
}

func (h *fakeHost) config(store *Store, yaml string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(store.NodeDir(), "sessions.yaml"), []byte(yaml), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *fakeHost) edit(yaml string) { h.t.Helper(); h.config(h.manager.store, yaml) }

// end is a holder that finished its own cleanup.
func (h *fakeHost) end(phase string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	final := *h.live
	final.Phase = phase
	if err := h.session.WriteState(final); err != nil {
		h.t.Error(err)
	}
	h.live, h.scope, h.socket = nil, nil, false
}

// powerLoss removes every process but leaves the on-disk record and socket.
func (h *fakeHost) powerLoss() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.live, h.scope, h.boot = nil, nil, "boot-2"
}

func (h *fakeHost) ensure() (ManagedStatus, error) {
	return h.manager.Ensure(context.Background(), "fixture")
}

func (h *fakeHost) marker(revision string) {
	h.t.Helper()
	state, _, err := h.session.ReadState()
	if err != nil {
		h.t.Fatal(err)
	}
	if revision == "" {
		revision = state.DeclarationRevision
	}
	if err := h.session.WriteStopMarker(StopMarker{Version: 1, Name: "fixture", DeclarationRevision: revision, Incarnation: state.Incarnation, StoppedAt: time.Now()}); err != nil {
		h.t.Fatal(err)
	}
}

func TestEnsureStartsOnceAndRecreatesAfterReboot(t *testing.T) {
	for _, crash := range []bool{false, true} {
		h := newFakeHost(t, hostYAML)
		for range 3 {
			if status, err := h.ensure(); err != nil || status.Classification != "running" {
				t.Fatal(status.Classification, err)
			}
		}
		if h.launches != 1 {
			t.Fatalf("launches = %d", h.launches)
		}
		if crash {
			h.powerLoss() // stale socket and a "running" record survive
			if status, err := h.manager.Status(context.Background(), "fixture"); err == nil || status.Classification != "holder_lost" {
				t.Fatal("fixture does not reproduce the stale record", status.Classification)
			}
		} else {
			h.end("stopped") // the reboot's SIGTERM, which leaves no marker
		}
		if status, err := h.ensure(); err != nil || status.Classification != "running" || h.launches != 2 {
			t.Fatal("reboot was not recovered", status.Classification, err, h.launches)
		}
		// The first launch uses the first-run argv, the recreation the restart argv.
		if h.restarts[0] || !h.restarts[1] {
			t.Fatal("wrong argv selection", h.restarts)
		}
	}
}

func TestEnsureHonorsStopMarkers(t *testing.T) {
	for _, phase := range []string{"stopped", "stopped_clean"} {
		h := newFakeHost(t, hostYAML)
		if _, err := h.ensure(); err != nil {
			t.Fatal(err)
		}
		h.marker("")
		h.end(phase)
		if status, _ := h.ensure(); status.Classification != phase || h.launches != 1 {
			t.Fatal("a stopped session came back", status.Classification)
		}
		h.edit(strings.Replace(hostYAML, "/tmp", "/", 1))
		if status, _ := h.ensure(); status.Classification != "config_conflict" || h.launches != 1 {
			t.Fatal("an edit overrode the stop", status.Classification)
		}
		if _, present, err := h.session.ReadStopMarker(); err != nil || !present {
			t.Fatal("unattended start cleared the marker", err)
		}
	}
}

func TestEnsureNeverReplacesUnprovenHolder(t *testing.T) {
	h := newFakeHost(t, hostYAML)
	if _, err := h.ensure(); err != nil {
		t.Fatal(err)
	}
	h.live = nil // holder killed, its child still in the scope
	if status, err := h.ensure(); !errors.Is(err, ErrManager) || status.Classification != "holder_lost" || h.launches != 1 || h.stops != 0 {
		t.Fatal("lost holder was replaced", status.Classification, err)
	}
}

func TestEnsureRetiresOnlyOldUnrecordedLaunch(t *testing.T) {
	h := newFakeHost(t, hostYAML)
	snapshot, _ := h.manager.store.LoadConfig()
	for _, age := range []time.Duration{0, 2 * launchGrace} {
		at := time.Now().Add(-age)
		pending := State{Version: 1, Name: "fixture", Incarnation: strings.Repeat("c", 32), Scope: ScopeIdentity{Name: "citadel-sess-fixture.scope", Manager: "user"}, ProtocolVersion: ProtocolVersion, BinaryVersion: "v1", StartedAt: at, UpdatedAt: at, FileRevision: snapshot.FileRevision, DeclarationRevision: snapshot.Sessions[0].Revision, Phase: "starting", Guarantee: "unconfirmed"}
		if err := h.session.WriteState(pending); err != nil {
			t.Fatal(err)
		}
		_, err := h.ensure()
		if age == 0 && (err == nil || h.launches != 0) {
			t.Fatal("an in-flight launch was replaced")
		}
		if age != 0 && (err != nil || h.launches != 1) {
			t.Fatal("an abandoned launch blocked the session", err)
		}
	}
}

func TestStopDisabledKeepsReenableWorking(t *testing.T) {
	h := newFakeHost(t, hostYAML)
	if _, err := h.ensure(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.manager.StopDisabled(context.Background(), "fixture"); !errors.Is(err, ErrConflict) || h.live == nil {
		t.Fatal("an enabled session was stopped", err)
	}
	h.edit(hostYAML + "    enabled: false\n")
	if status, err := h.manager.StopDisabled(context.Background(), "fixture"); err != nil || status.Classification != "disabled" || h.live != nil {
		t.Fatal(status.Classification, err)
	}
	if _, err := h.ensure(); err == nil || h.launches != 1 {
		t.Fatal("a disabled session started")
	}
	h.edit(hostYAML)
	if status, err := h.ensure(); err != nil || status.Classification != "running" {
		t.Fatal("re-enabled session stayed down", status.Classification, err)
	}
	// An operator stop outlives a disable and re-enable.
	h.marker("")
	h.edit(hostYAML + "    enabled: false\n")
	if _, err := h.manager.StopDisabled(context.Background(), "fixture"); err != nil {
		t.Fatal(err)
	}
	if _, present, _ := h.session.ReadStopMarker(); !present {
		t.Fatal("operator stop marker was removed")
	}
}

func TestStopDisabledStopsExactScopeOfLostHolder(t *testing.T) {
	h := newFakeHost(t, hostYAML)
	if _, err := h.ensure(); err != nil {
		t.Fatal(err)
	}
	h.live = nil
	h.edit(hostYAML + "    enabled: false\n")
	if _, err := h.manager.StopDisabled(context.Background(), "fixture"); err != nil || h.stops != 1 {
		t.Fatal(err, h.stops)
	}
}

func TestEnsureResumeGuard(t *testing.T) {
	const id = "0b9e3c1a-1111-4222-8333-444455556666"
	bin, state := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	yaml := "sessions:\n  - name: fixture\n    harness: claude-code\n    command: [claude, --resume, " + id + "]\n    cwd: /tmp\n    path_prepend: [" + bin + "]\n    env: {CLAUDE_CONFIG_DIR: " + state + "}\n"
	h := newFakeHost(t, strings.Replace(yaml, "--resume, "+id, "--continue", 1))
	if status, err := h.ensure(); !errors.Is(err, ErrResume) || status.Classification != resumeUnpinned {
		t.Fatal(status.Classification, err)
	}
	h.edit(yaml)
	if status, err := h.ensure(); !errors.Is(err, ErrResume) || status.Classification != resumeMissing || h.launches != 0 {
		t.Fatal(status.Classification, err)
	}
	project := filepath.Join(state, "projects", "-tmp")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, id+".jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if status, err := h.ensure(); err != nil || status.Classification != "running" {
		t.Fatal(status.Classification, err)
	}
}
