//go:build linux

package acpsession

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// runPdeathParent runs the stand-in supervisor when the binary is started as one.
func runPdeathParent() bool {
	if len(os.Args) < 2 || os.Args[1] != "pdeath-parent" {
		return false
	}
	pdeathParent()
	return true
}

// pdeathParent is a stand-in supervisor: it starts a long-lived child through
// the real starter, reports the child's pid and waits to be killed.
func pdeathParent() {
	st, err := NewStarter()
	if err != nil {
		os.Exit(2)
	}
	p, err := st.Start(Spec{Path: "/bin/sh", Args: []string{"-c", "echo $$; exec sleep 300"}, Env: []string{"PATH=/usr/bin:/bin"}, Dir: "/"})
	if err != nil {
		os.Exit(3)
	}
	line, _ := bufio.NewReader(p.Stdout()).ReadString('\n')
	_, _ = os.Stdout.WriteString(line)
	time.Sleep(time.Hour)
}

// A supervisor that is killed outright (no chance to run any cleanup) does not
// leave its harness running.
func TestKilledSupervisorDoesNotLeaveTheChildRunning(t *testing.T) {
	cmd := exec.Command(os.Args[0], "pdeath-parent")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("child pid %q: %v", line, err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the child is not running before the kill")
	}
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	if !pidGone(pid) {
		t.Fatal("the child outlived its killed supervisor")
	}
}
