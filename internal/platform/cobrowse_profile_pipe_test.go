//go:build linux

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
)

func TestBuildChromeArgs_PipeOpensNoPort(t *testing.T) {
	args := buildXvfbChromeArgs(9333, "/p", "http://example.test/", LaunchOptions{Pipe: true})
	if args[0] != "--remote-debugging-pipe" {
		t.Fatalf("missing the pipe flag: %v", args)
	}
	for _, a := range args {
		if strings.HasPrefix(a, "--remote-debugging-port") || strings.HasPrefix(a, "--remote-debugging-address") {
			t.Fatalf("a pipe launch must not also open a port: %v", args)
		}
	}
}

// chooserRunner always offers a container and records what it was launched with.
type chooserRunner struct {
	xvfbRunner
	asked bool
	got   LaunchOptions
	stops int
}

func (r *chooserRunner) useContainer(bool) bool { r.asked = true; return true }
func (r *chooserRunner) Launch(_, _ string, lo LaunchOptions) (*cobrowseProc, error) {
	r.got = lo
	return &cobrowseProc{debugPort: 9100, stop: func() error { r.stops++; return nil }}, nil
}

func TestSavedProfileNeverRunsBehindATCPPort(t *testing.T) {
	r := &chooserRunner{}
	prev, prevDetached := activeBrowserRunner, detachedWorker.Load()
	activeBrowserRunner = r
	detachedWorker.Store(true)
	t.Cleanup(func() { activeBrowserRunner = prev; detachedWorker.Store(prevDetached) })
	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	m.useResolver = true
	m.SetEgressRequired(func() bool { return false })
	prevReg := registryDirResolver
	reg := t.TempDir()
	registryDirResolver = func() string { return reg }
	t.Cleanup(func() { registryDirResolver = prevReg })

	// This runner ignores Pipe and reports a TCP port, so the start is refused,
	// its browser stopped and the unlocked profile closed unsealed.
	p := &fakeProfile{}
	_, err := m.StartSessionWithProfile("", p)
	if !errors.Is(err, errPipeRefused) || r.stops != 1 {
		t.Fatalf("err = %v, stops = %d; want a refusal that stops the browser", err, r.stops)
	}
	if _, persisted, closed := p.counts(); persisted != 0 || closed == 0 {
		t.Fatalf("persisted=%d closed=%d after a refused start", persisted, closed)
	}
	if !r.got.Pipe || r.got.UseContainer || r.got.Detach || r.asked {
		t.Fatalf("launch options = %+v, container asked = %v", r.got, r.asked)
	}
}

// TestLocalModeSessionNeverRunsBehindATCPPort pins #1584: a local mode session
// asks for the pipe even without a saved profile, and a runner that hands back a
// TCP port is refused.
func TestLocalModeSessionNeverRunsBehindATCPPort(t *testing.T) {
	r := &chooserRunner{}
	prev := activeBrowserRunner
	activeBrowserRunner = r
	t.Cleanup(func() { activeBrowserRunner = prev })

	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	m.SetEgressRequired(func() bool { return false })
	m.EnableLocalMode()
	if _, err := m.StartSession(""); !errors.Is(err, errPipeRefused) || r.stops != 1 {
		t.Fatalf("err = %v, stops = %d; want a refusal that stops the browser", err, r.stops)
	}
	if !r.got.Pipe || r.got.UseContainer || r.got.Detach || r.asked {
		t.Fatalf("local mode launch options = %+v, container asked = %v", r.got, r.asked)
	}
}

// TestNodeWideTrackingSessionKeepsTCPContainerAndDetach uses the singleton's own
// configuration, which tracks pages: tracking must not select the pipe.
func TestNodeWideTrackingSessionKeepsTCPContainerAndDetach(t *testing.T) {
	r := &chooserRunner{}
	prev, prevDetached, prevReg := activeBrowserRunner, detachedWorker.Load(), registryDirResolver
	reg := t.TempDir()
	activeBrowserRunner = r
	detachedWorker.Store(true)
	registryDirResolver = func() string { return reg }
	t.Cleanup(func() {
		activeBrowserRunner, registryDirResolver = prev, prevReg
		detachedWorker.Store(prevDetached)
	})
	m := newNodeCobrowseSessionManager(trustedBaseDir(t), 8)
	m.SetEgressRequired(func() bool { return false })
	if !m.TargetsEnabled() || m.LocalMode() {
		t.Fatalf("node-wide manager: tracking = %v, local mode = %v", m.TargetsEnabled(), m.LocalMode())
	}
	t.Cleanup(func() { _ = m.StopAll() })
	// The fake browser answers nothing; only the launch options matter here.
	if _, err := m.StartSession(""); errors.Is(err, errPipeRefused) {
		t.Fatalf("node-wide session refused for the pipe: %v", err)
	}
	if !r.asked || r.got.Pipe || !r.got.UseContainer || !r.got.Detach {
		t.Fatalf("node-wide launch options = %+v, container asked = %v", r.got, r.asked)
	}
}

// installPipeLauncher makes every launch report a pipe handle with live,
// adoptable-looking processes (see newAdoptEnv) and a scope.
func installPipeLauncher(t *testing.T) (handle int, stops *atomic.Int32) {
	t.Helper()
	handle, stops = cdppipe.HandleBase+7, &atomic.Int32{}
	prev := launchCobrowseProc
	launchCobrowseProc = func(string, string, LaunchOptions) (*cobrowseProc, error) {
		return &cobrowseProc{
			debugPort: handle, browserID: "b", browserPID: 100001, browserScope: "scope",
			exited: make(chan struct{}), stop: func() error { stops.Add(1); return nil },
		}, nil
	}
	t.Cleanup(func() { launchCobrowseProc = prev; dropTargetSet(handle) })
	return handle, stops
}

// TestPipeSessionIsNeverAdopted covers the three ways a pipe session could reach
// another process: its record, a self-restart and a worker shutdown.
func TestPipeSessionIsNeverAdopted(t *testing.T) {
	newAdoptEnv(t)
	base := trustedBaseDir(t)
	_, stops := installPipeLauncher(t)
	prevDetached := detachedWorker.Load()
	detachedWorker.Store(true)
	t.Cleanup(func() { detachedWorker.Store(prevDetached) })
	m := adoptMgr(base)

	st, err := m.StartSession("")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := loadRecord(m.registryDir(), st.ID)
	if err != nil || !rec.Pipe || rec.DebugPort != 0 {
		t.Fatalf("record = %+v, %v; want a pipe session with no port", rec, err)
	}
	if err := verifyAdoptable(base, st.Profile, rec); err == nil || !strings.Contains(err.Error(), "pipe session") {
		t.Fatalf("verifyAdoptable = %v, want the pipe refusal", err)
	}
	rec.Pipe, rec.DebugPort = false, 9001
	if err := verifyAdoptable(base, st.Profile, rec); err != nil {
		t.Fatalf("the same record over TCP should be adoptable: %v", err)
	}

	m.prepareSelfRestart(EndedReasonNodeUpdate, "to v9")
	if _, ok := m.SessionStatus(st.ID); ok || stops.Load() != 1 {
		t.Fatalf("pipe session left running across a self-restart, stops = %d", stops.Load())
	}
	if e, ok := m.EndedSession(st.ID); !ok || e.Reason != EndedReasonNodeUpdate {
		t.Fatalf("ended = %+v %v", e, ok)
	}

	if _, err = m.StartSession(""); err != nil {
		t.Fatal(err)
	}
	if err := m.ShutdownSessions(); err != nil || stops.Load() != 2 {
		t.Fatalf("shutdown = %v, stops = %d; want the pipe session stopped", err, stops.Load())
	}
}

func TestPipeRequiredFor(t *testing.T) {
	for _, c := range []struct{ saved, local, want bool }{
		{false, false, false}, {true, false, true}, {false, true, true}, {true, true, true},
	} {
		if got := pipeRequiredFor(c.saved, c.local); got != c.want {
			t.Errorf("pipeRequiredFor(%v, %v) = %v", c.saved, c.local, got)
		}
	}
}

func TestContainerLaunchRefusesAPipe(t *testing.T) {
	s := &selectingRunner{host: xvfbRunner{}}
	if _, err := s.Launch(t.TempDir(), "", LaunchOptions{Pipe: true, UseContainer: true}); !errors.Is(err, errPipeRefused) {
		t.Fatalf("err = %v, want %v", err, errPipeRefused)
	}
}

func TestPipeBrowserBinarySkipsLauncherScripts(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	script := write("some-launcher", "#!/bin/sh\n")
	if got, err := pipeBrowserBinary(script); err == nil {
		t.Fatalf("unknown launcher script accepted as %s", got)
	}
	elf := write("chrome", "\x7fELF rest")
	link := filepath.Join(t.TempDir(), "google-chrome")
	if err := os.Symlink(script, link); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{link, elf} {
		if got, err := pipeBrowserBinary(name); err != nil || got != elf {
			t.Fatalf("pipeBrowserBinary(%s) = %q, %v; want %s", name, got, err, elf)
		}
	}
}
