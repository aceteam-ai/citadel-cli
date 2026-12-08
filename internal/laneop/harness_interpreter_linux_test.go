//go:build linux

package laneop

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// interpreterFixture is a harness script run by interpreter-like executables.
// Each interpreter is a private copy of the shell, so a copy is a distinct
// inode with the same contents: only the inode tells the pinned one apart.
type interpreterFixture struct {
	dir         string
	script      string
	scriptInfo  os.FileInfo
	interpreter string
}

func newInterpreterFixture(t *testing.T) *interpreterFixture {
	t.Helper()
	shell, err := exec.LookPath("sh")
	if err != nil {
		unavailable(t, "no sh")
	}
	body, err := os.ReadFile(shell)
	if err != nil {
		unavailable(t, "cannot read sh")
	}
	fx := &interpreterFixture{dir: t.TempDir()}
	fx.interpreter = fx.copyInterpreter(t, "node", body)
	fx.script = filepath.Join(fx.dir, "cli.js")
	if err := os.WriteFile(fx.script, []byte(`echo $$ > "$HP"; while :; do sleep 1; done`+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if fx.scriptInfo, err = os.Stat(fx.script); err != nil {
		t.Fatal(err)
	}
	return fx
}

func (fx *interpreterFixture) copyInterpreter(t *testing.T, name string, body []byte) string {
	t.Helper()
	path := filepath.Join(fx.dir, name)
	if err := os.WriteFile(path, body, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func (fx *interpreterFixture) pin(t *testing.T, interpreter string) installedHarness {
	t.Helper()
	info, err := os.Stat(interpreter)
	if err != nil {
		t.Fatal(err)
	}
	return installedHarness{path: fx.script, info: fx.scriptInfo, interpreter: interpreter, interpreterInfo: info}
}

// run starts the script under the given interpreter and returns its pid once
// the script is executing.
func (fx *interpreterFixture) run(t *testing.T, interpreter string) int {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	cmd := exec.Command(interpreter, fx.script)
	cmd.Env = append(os.Environ(), "HP="+pidFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	if got := readPIDFile(t, pidFile); got != cmd.Process.Pid {
		t.Fatalf("script reported pid %d, started %d", got, cmd.Process.Pid)
	}
	return cmd.Process.Pid
}

// TestInterpreterPinOnRealProcessTree runs one harness script under real
// processes. The script is the pinned script every time; only the interpreter
// binary differs, so this fails if the interpreter inode is not checked.
func TestInterpreterPinOnRealProcessTree(t *testing.T) {
	uid := uint32(os.Getuid())
	ctx := context.Background()
	const harness = "claude-code"

	t.Run("the pinned interpreter running the pinned script is the harness", func(t *testing.T) {
		fx := newInterpreterFixture(t)
		pid := fx.run(t, fx.interpreter)
		target := fx.pin(t, fx.interpreter)
		if !harnessProcessAt("/proc", pid, target, uid) {
			t.Fatal("pinned interpreter and script refused")
		}
		verify := newHarnessVerifier(map[string][]installedHarness{harness: {target}})
		if !verify(ctx, os.Getpid(), harness) {
			t.Fatal("verifier refused the pinned interpreter and script")
		}
	})

	t.Run("another interpreter running the same script is refused", func(t *testing.T) {
		fx := newInterpreterFixture(t)
		body, err := os.ReadFile(fx.interpreter)
		if err != nil {
			t.Fatal(err)
		}
		other := fx.copyInterpreter(t, "node-other", body)
		pid := fx.run(t, other)
		target := fx.pin(t, fx.interpreter)
		if harnessProcessAt("/proc", pid, target, uid) {
			t.Fatal("a copy of the interpreter at another inode was accepted")
		}
		verify := newHarnessVerifier(map[string][]installedHarness{harness: {target}})
		if verify(ctx, os.Getpid(), harness) {
			t.Fatal("verifier accepted a script run by another interpreter")
		}
		// The same process is the harness once its own interpreter is the pin.
		if !harnessProcessAt("/proc", pid, fx.pin(t, other), uid) {
			t.Fatal("control: the process is not identifiable under its own interpreter pin")
		}
	})

	t.Run("an interpreter replaced after pinning is refused", func(t *testing.T) {
		fx := newInterpreterFixture(t)
		pid := fx.run(t, fx.interpreter)
		target := fx.pin(t, fx.interpreter)
		body, err := os.ReadFile(fx.interpreter)
		if err != nil {
			t.Fatal(err)
		}
		// The running process keeps its inode; the pinned path now names a
		// new file with the same contents.
		if err := os.Rename(fx.interpreter, fx.interpreter+".old"); err != nil {
			t.Fatal(err)
		}
		fx.copyInterpreter(t, filepath.Base(fx.interpreter), body)
		if harnessProcessAt("/proc", pid, target, uid) {
			t.Fatal("a replaced interpreter install was accepted")
		}
	})

	t.Run("a native pin never matches a script process", func(t *testing.T) {
		fx := newInterpreterFixture(t)
		pid := fx.run(t, fx.interpreter)
		info, err := os.Stat(fx.interpreter)
		if err != nil {
			t.Fatal(err)
		}
		native := installedHarness{path: fx.interpreter, info: info}
		if !harnessProcessAt("/proc", pid, native, uid) {
			t.Fatal("control: native pin of the running executable refused")
		}
		if harnessProcessAt("/proc", pid, installedHarness{path: fx.script, info: fx.scriptInfo}, uid) {
			t.Fatal("a script pin with no interpreter matched the interpreter process")
		}
	})
}
