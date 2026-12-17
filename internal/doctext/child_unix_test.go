//go:build !windows

package doctext

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// platformFakeChild holds the fake-child modes that need POSIX calls.
func platformFakeChild(mode string) (int, bool) {
	switch mode {
	case "sigkill":
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		time.Sleep(time.Hour)
	case "pdeath-parent":
		// Start a hanging child the way extraction does, record its pid and exit.
		cmd := exec.Command(os.Args[0])
		cmd.Env = []string{"DOCTEXT_FAKE_CHILD=hang"}
		if _, _, err := startChild(cmd); err != nil {
			return 1, true
		}
		_ = os.WriteFile(filepath.Join(os.Getenv("DOCTEXT_FAKE_DIR"), "pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
		return 0, true
	}
	return 0, false
}

func processGone(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return true
	}
	// A killed orphan may linger as a zombie until its new parent reaps it.
	if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		if i := strings.LastIndexByte(string(b), ')'); i > 0 && i+2 < len(b) && b[i+2] == 'Z' {
			return true
		}
	}
	return false
}

// TestChildDiesWithTheWorker pins Pdeathsig: a child whose parent exits without
// cleaning up is killed by the kernel.
func TestChildDiesWithTheWorker(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("parent-death signal is Linux only")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0])
	cmd.Env = []string{"DOCTEXT_FAKE_CHILD=pdeath-parent", "DOCTEXT_FAKE_DIR=" + dir}
	if err := cmd.Run(); err != nil {
		t.Fatalf("helper parent: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(string(b))
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) }) // only a child this test started
	deadline := time.Now().Add(5 * time.Second)
	for !processGone(pid) {
		if time.Now().After(deadline) {
			t.Fatal("the child outlived its parent")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
