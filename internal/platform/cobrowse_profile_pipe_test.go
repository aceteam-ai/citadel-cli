//go:build linux

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

// TestLocalModeSessionNeverRunsBehindATCPPort pins #1584: a page-tracking
// (local mode) session asks for the pipe even without a saved profile, and a
// runner that hands back a TCP port is refused; a node-wide throwaway session
// is unchanged.
func TestLocalModeSessionNeverRunsBehindATCPPort(t *testing.T) {
	r := &chooserRunner{}
	prev := activeBrowserRunner
	activeBrowserRunner = r
	t.Cleanup(func() { activeBrowserRunner = prev })

	m := newCobrowseSessionManager(trustedBaseDir(t), 8)
	m.SetEgressRequired(func() bool { return false })
	m.EnableTargetTracking(nil, nil)
	if _, err := m.StartSession(""); !errors.Is(err, errPipeRefused) || r.stops != 1 {
		t.Fatalf("err = %v, stops = %d; want a refusal that stops the browser", err, r.stops)
	}
	if !r.got.Pipe || r.got.UseContainer || r.got.Detach {
		t.Fatalf("local mode launch options = %+v", r.got)
	}

	// Pipe starts true so a runner that was never launched fails the check.
	r2 := &chooserRunner{got: LaunchOptions{Pipe: true}}
	activeBrowserRunner = r2
	node := newCobrowseSessionManager(trustedBaseDir(t), 8)
	node.SetEgressRequired(func() bool { return false })
	// The fake browser answers nothing, so the start fails later; only the
	// launch options matter here.
	if _, err := node.StartSession(""); errors.Is(err, errPipeRefused) {
		t.Fatalf("node-wide throwaway session refused for the pipe: %v", err)
	}
	if r2.got.Pipe {
		t.Fatalf("node-wide throwaway session asked for the pipe: %+v", r2.got)
	}
}

func TestPipeRequiredFor(t *testing.T) {
	for _, c := range []struct{ saved, tracking, want bool }{
		{false, false, false}, {true, false, true}, {false, true, true}, {true, true, true},
	} {
		if got := pipeRequiredFor(c.saved, c.tracking); got != c.want {
			t.Errorf("pipeRequiredFor(%v, %v) = %v", c.saved, c.tracking, got)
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
