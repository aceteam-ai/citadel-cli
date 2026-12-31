package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type fakeVirtualProcess struct {
	pid     int
	stopped bool
}

func (p *fakeVirtualProcess) PID() int    { return p.pid }
func (p *fakeVirtualProcess) Stop() error { p.stopped = true; return nil }

func TestVirtualDesktopOwnedLifecycle(t *testing.T) {
	dir := t.TempDir()
	var calls []string
	var processes []*fakeVirtualProcess
	removed := map[string]bool{}
	xvfbStarted := false
	v := &VirtualDesktop{ops: virtualDesktopOps{
		lookPath: func(name string) (string, error) { return name, nil },
		start: func(name string, args, env []string, parentDeath bool) (virtualProcess, error) {
			if name == "Xvfb" {
				xvfbStarted = true
			}
			if !parentDeath {
				t.Fatalf("%s missing parent-death guard", name)
			}
			calls = append(calls, name+" "+strings.Join(args, " "))
			if name == "x11vnc" && (!strings.Contains(calls[len(calls)-1], "-localhost") || strings.Contains(calls[len(calls)-1], "-bg")) {
				t.Fatalf("x11vnc must stay owned and loopback only: %s", calls[len(calls)-1])
			}
			p := &fakeVirtualProcess{pid: 300 + len(processes)}
			processes = append(processes, p)
			return p, nil
		},
		freeDisplay: func() int { return 112 },
		ready:       func(path string) bool { return xvfbStarted && path == virtualSocketPath(112) },
		vncReady:    func(port int) bool { return port == 5900 },
		readLock:    func(path string) ([]byte, error) { return []byte("300\n"), nil },
		alive: func(pid int) bool {
			for _, p := range processes {
				if p.pid == pid {
					return !p.stopped
				}
			}
			return false
		},
		remove:    func(path string) error { removed[path] = true; return nil },
		mkdirTemp: func() (string, error) { return os.MkdirTemp(dir, "private-") },
	}}
	defer v.Stop()
	if err := v.Start(5900); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 || !strings.HasPrefix(calls[0], "Xvfb :112 -screen 0 1440x900x24 -nolisten tcp -auth ") || !strings.HasPrefix(calls[1], "openbox ") || !strings.HasPrefix(calls[2], "x11vnc -display :112 -rfbport 5900 -localhost -nopw -forever -quiet -auth ") {
		t.Fatalf("unexpected argv: %v", calls)
	}
	if got := os.Getenv("DISPLAY"); got != ":112" {
		t.Fatalf("DISPLAY = %q", got)
	}
	auth := os.Getenv("XAUTHORITY")
	if info, err := os.Stat(auth); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private authority: %v, %v", info, err)
	}
	privateDir := filepath.Dir(auth)
	v.Stop()
	for _, p := range processes {
		if !p.stopped {
			t.Fatalf("process %d left running", p.pid)
		}
	}
	if !reflect.DeepEqual(removed, map[string]bool{virtualSocketPath(112): true, virtualLockPath(112): true}) {
		t.Fatalf("removed %v", removed)
	}
	if _, err := os.Stat(privateDir); !os.IsNotExist(err) {
		t.Fatalf("private dir remains: %v", err)
	}
}

func TestVirtualDesktopDoesNotRemoveForeignLock(t *testing.T) {
	removed := false
	v := &VirtualDesktop{display: 112, xvfb: &fakeVirtualProcess{pid: 300}, ops: virtualDesktopOps{
		readLock: func(string) ([]byte, error) { return []byte("301\n"), nil },
		alive:    func(int) bool { return false },
		remove:   func(string) error { removed = true; return nil },
	}}
	v.Stop()
	if removed {
		t.Fatal("foreign lock or socket removed")
	}
}

func TestVirtualDesktopDoesNotRemoveLiveLock(t *testing.T) {
	removed := false
	v := &VirtualDesktop{display: 112, xvfb: &fakeVirtualProcess{pid: 300}, ops: virtualDesktopOps{
		readLock: func(string) ([]byte, error) { return []byte("300\n"), nil },
		alive:    func(int) bool { return true },
		remove:   func(string) error { removed = true; return nil },
	}}
	v.Stop()
	if removed {
		t.Fatal("live lock or socket removed")
	}
}

func TestVirtualDesktopMissingDependency(t *testing.T) {
	v := &VirtualDesktop{ops: virtualDesktopOps{lookPath: func(name string) (string, error) {
		if name == "Xvfb" {
			return "", fmt.Errorf("missing")
		}
		return name, nil
	}}}
	if err := v.Start(5900); err == nil || !strings.Contains(err.Error(), "Xvfb missing") {
		t.Fatalf("error = %v", err)
	}
}
