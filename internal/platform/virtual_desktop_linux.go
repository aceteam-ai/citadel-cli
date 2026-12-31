package platform

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type virtualProcess interface {
	PID() int
	Stop() error
}

type osVirtualProcess struct{ cmd *exec.Cmd }

func (p osVirtualProcess) PID() int { return p.cmd.Process.Pid }
func (p osVirtualProcess) Stop() error {
	_ = p.cmd.Process.Kill()
	err := p.cmd.Wait()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil
	}
	return err
}

type virtualDesktopOps struct {
	lookPath    func(string) (string, error)
	start       func(string, []string, []string, bool) (virtualProcess, error)
	freeDisplay func() int
	ready       func(string) bool
	vncReady    func(int) bool
	readLock    func(string) ([]byte, error)
	alive       func(int) bool
	remove      func(string) error
	mkdirTemp   func() (string, error)
}

func defaultVirtualDesktopOps() virtualDesktopOps {
	return virtualDesktopOps{
		lookPath: exec.LookPath,
		start: func(name string, args, env []string, parentDeath bool) (virtualProcess, error) {
			cmd := exec.Command(name, args...)
			cmd.Env = env
			if parentDeath {
				cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
			}
			if err := cmd.Start(); err != nil {
				return nil, err
			}
			return osVirtualProcess{cmd}, nil
		},
		freeDisplay: findFreeDisplay,
		ready:       fileExists,
		vncReady: func(port int) bool {
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
			if err != nil {
				return false
			}
			_ = conn.Close()
			return true
		},
		readLock:  os.ReadFile,
		alive:     func(pid int) bool { return syscall.Kill(pid, 0) == nil },
		remove:    os.Remove,
		mkdirTemp: func() (string, error) { return os.MkdirTemp("", "citadel-desktop-*") },
	}
}

// VirtualDesktop owns only processes and files it created. A fresh instance is
// needed for each work process; it never adopts or stops an unrelated server.
type VirtualDesktop struct {
	ops                 virtualDesktopOps
	xvfb, wm, vnc       virtualProcess
	display             int
	privateDir          string
	oldDisplay, oldAuth string
	hadDisplay, hadAuth bool
	envSet              bool
}

func NewVirtualDesktop() *VirtualDesktop { return &VirtualDesktop{ops: defaultVirtualDesktopOps()} }

func DesktopDisplayActive() bool { return hasActiveXServer() }

func (v *VirtualDesktop) Start(port int) error {
	if v.xvfb != nil {
		if v.vnc != nil && v.ops.alive != nil && v.ops.alive(v.vnc.PID()) {
			return nil
		}
		v.Stop()
		if v.xvfb != nil {
			return fmt.Errorf("previous virtual display is still running")
		}
	}
	if err := ValidateVNCPort(port); err != nil {
		return err
	}
	for _, name := range []string{"Xvfb", "x11vnc"} {
		if _, err := v.ops.lookPath(name); err != nil {
			return fmt.Errorf("%s missing: %w", name, err)
		}
	}
	wm := ""
	for _, name := range []string{"openbox", "fluxbox", "twm"} {
		if _, err := v.ops.lookPath(name); err == nil {
			wm = name
			break
		}
	}
	if wm == "" {
		return fmt.Errorf("window manager missing: install openbox, fluxbox, or twm")
	}
	dir, err := v.ops.mkdirTemp()
	if err != nil {
		return err
	}
	v.privateDir = dir
	auth := filepath.Join(dir, "Xauthority")
	managedXvfbMu.Lock()
	n := v.ops.freeDisplay()
	v.display = n
	if n < 0 || v.ops.ready(virtualSocketPath(n)) || v.ops.ready(virtualLockPath(n)) {
		managedXvfbMu.Unlock()
		v.Stop()
		return fmt.Errorf("no free X display available")
	}
	display := fmt.Sprintf(":%d", n)
	if err := writeVirtualXAuthority(auth, n); err != nil {
		managedXvfbMu.Unlock()
		v.Stop()
		return err
	}
	env := []string{}
	for _, value := range withDisplay(os.Environ(), display) {
		if !strings.HasPrefix(value, "XAUTHORITY=") {
			env = append(env, value)
		}
	}
	env = append(env, "XAUTHORITY="+auth)
	v.xvfb, err = v.ops.start("Xvfb", []string{display, "-screen", "0", "1440x900x24", "-nolisten", "tcp", "-auth", auth}, env, true)
	if err == nil {
		socket := virtualSocketPath(n)
		deadline := time.Now().Add(8 * time.Second)
		for !v.ops.ready(socket) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if !v.ops.ready(socket) {
			err = fmt.Errorf("Xvfb display %s did not become ready", display)
		}
	}
	managedXvfbMu.Unlock()
	if err != nil {
		v.Stop()
		return fmt.Errorf("start virtual display: %w", err)
	}
	v.wm, err = v.ops.start(wm, nil, env, true)
	if err != nil {
		v.Stop()
		return fmt.Errorf("start window manager: %w", err)
	}
	v.vnc, err = v.ops.start("x11vnc", []string{"-display", display, "-rfbport", strconv.Itoa(port), "-localhost", "-nopw", "-forever", "-quiet", "-auth", auth}, env, true)
	if err != nil {
		v.Stop()
		return fmt.Errorf("start x11vnc: %w", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !v.ops.vncReady(port) && v.ops.alive(v.vnc.PID()) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if !v.ops.vncReady(port) || !v.ops.alive(v.vnc.PID()) {
		v.Stop()
		return fmt.Errorf("x11vnc did not become ready on loopback")
	}
	v.oldDisplay, v.hadDisplay = os.LookupEnv("DISPLAY")
	v.oldAuth, v.hadAuth = os.LookupEnv("XAUTHORITY")
	v.envSet = true
	if err := os.Setenv("DISPLAY", display); err != nil {
		v.Stop()
		return err
	}
	if err := os.Setenv("XAUTHORITY", auth); err != nil {
		v.Stop()
		return err
	}
	return nil
}

func virtualSocketPath(n int) string { return fmt.Sprintf("/tmp/.X11-unix/X%d", n) }
func virtualLockPath(n int) string   { return fmt.Sprintf("/tmp/.X%d-lock", n) }

func (v *VirtualDesktop) Stop() {
	if v.envSet {
		if v.hadDisplay {
			_ = os.Setenv("DISPLAY", v.oldDisplay)
		} else {
			_ = os.Unsetenv("DISPLAY")
		}
		if v.hadAuth {
			_ = os.Setenv("XAUTHORITY", v.oldAuth)
		} else {
			_ = os.Unsetenv("XAUTHORITY")
		}
		v.envSet = false
	}
	for _, p := range []virtualProcess{v.vnc, v.wm, v.xvfb} {
		if p != nil {
			_ = p.Stop()
		}
	}
	xvfbAlive := v.xvfb != nil && v.ops.alive != nil && v.ops.alive(v.xvfb.PID())
	if v.xvfb != nil {
		// Xvfb writes its PID to the lock. Remove the shared paths only when
		// they still belong to this exact process, after it has exited.
		lock := virtualLockPath(v.display)
		if b, err := v.ops.readLock(lock); err == nil && strings.TrimSpace(string(b)) == strconv.Itoa(v.xvfb.PID()) && !xvfbAlive {
			_ = v.ops.remove(virtualSocketPath(v.display))
			_ = v.ops.remove(lock)
		}
	}
	if xvfbAlive {
		return
	}
	if v.privateDir != "" {
		_ = os.RemoveAll(v.privateDir)
	}
	v.xvfb, v.wm, v.vnc = nil, nil, nil
	v.privateDir = ""
}

// Xauthority accepts a wildcard-family MIT cookie; the file and containing
// directory are private, so only this worker and its children can connect.
func writeVirtualXAuthority(path string, display int) error {
	cookie := make([]byte, 16)
	if _, err := rand.Read(cookie); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := binary.Write(f, binary.BigEndian, uint16(65535)); err != nil {
		return err
	}
	for _, part := range [][]byte{nil, []byte(strconv.Itoa(display)), []byte("MIT-MAGIC-COOKIE-1"), cookie} {
		length := uint16(len(part))
		if err := binary.Write(f, binary.BigEndian, length); err != nil {
			return err
		}
		if _, err := f.Write(part); err != nil {
			return err
		}
	}
	return nil
}
