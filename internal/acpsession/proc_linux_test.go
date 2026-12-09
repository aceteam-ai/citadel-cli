//go:build linux

package acpsession

import (
	"bufio"
	"os"
	"os/exec"
	"runtime"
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
// the real starter from a goroutine that has locked its OS thread and then
// exits (which makes the runtime end that thread), reports the child's pid,
// then reports whether the child is still alive after that thread is gone, and
// waits to be killed. Pdeathsig is tied to the thread that forked: a starter
// that forked from the caller's own thread would have the child killed the
// moment that thread ended.
func pdeathParent() {
	// Keep the main goroutine on the process's main thread, which can never be
	// terminated, so the goroutine below runs on a thread that can.
	runtime.LockOSThread()
	st, err := NewStarter()
	if err != nil {
		os.Exit(2)
	}
	var p Proc
	started := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread ends with this goroutine
		var err error
		p, err = st.Start(Spec{Path: "/bin/sh", Args: []string{"-c", "echo $$; exec sleep 300"}, Env: []string{"PATH=/usr/bin:/bin"}, Dir: "/"})
		started <- err
	}()
	if err := <-started; err != nil {
		os.Exit(3)
	}
	line, _ := bufio.NewReader(p.Stdout()).ReadString('\n')
	pid, _ := strconv.Atoi(strings.TrimSpace(line))
	if pid <= 0 {
		line = "0\n"
	}
	_, _ = os.Stdout.WriteString(line)
	time.Sleep(500 * time.Millisecond)
	if pid > 0 && syscall.Kill(pid, 0) == nil {
		_, _ = os.Stdout.WriteString("alive\n")
	} else {
		_, _ = os.Stdout.WriteString("dead\n")
	}
	time.Sleep(time.Hour)
}

// A supervisor that is killed outright (no chance to run any cleanup) does not
// leave its harness's top process running; and starting the harness from a
// goroutine whose OS thread then ends does not kill it early. Only the process
// the supervisor started gets the signal: anything it started in turn lives on
// (the group sweep covers a clean exit, not a kill of the supervisor).
func TestKilledSupervisorDoesNotLeaveTheChildRunning(t *testing.T) {
	cmd := exec.Command(os.Args[0], "pdeath-parent")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(out)
	line, _ := br.ReadString('\n')
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || pid <= 0 {
		status, _ := br.ReadString('\n')
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("no child pid (%q, status %q): the child died when the goroutine that started it ended, so it was forked from that goroutine's own thread", line, status)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	// The thread that forked the child has ended by now; the child must not
	// have died with it.
	status, _ := br.ReadString('\n')
	if strings.TrimSpace(status) != "alive" {
		t.Fatalf("the child died when the goroutine that started it ended (status %q): it was forked from that goroutine's own thread", status)
	}
	if syscall.Kill(pid, 0) != nil {
		t.Fatal("the child is not running before the kill")
	}
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	if !pidGone(pid) {
		t.Fatal("the child outlived its killed supervisor")
	}
}
