package cmd

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/worklock"
)

func TestWorkerStopReportsForegroundWorker(t *testing.T) {
	if os.Getenv("CITADEL_STOP_TEST_HELPER") != "1" {
		// The Unix detector deliberately ignores lock holders whose process
		// command line does not identify Citadel. Use a named child on all OSes.
		child := exec.Command(os.Args[0], "-test.run=^TestWorkerStopReportsForegroundWorker$", "--", "citadel-worker")
		child.Env = append(os.Environ(), "CITADEL_STOP_TEST_HELPER=1")
		if output, err := child.CombinedOutput(); err != nil {
			t.Fatalf("foreground worker helper: %v\n%s", err, output)
		}
		return
	}
	nodeDir := t.TempDir()
	stateDir := filepath.Join(nodeDir, "network")
	lock, err := worklock.Acquire(stateDir, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	var out bytes.Buffer
	err = stopWorkerAndReport(nodeDir, stateDir, time.Second, &out)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("PID %d", os.Getpid())) || !strings.Contains(err.Error(), "scheduled task") {
		t.Fatalf("worker stop must report the foreground worker: err=%v out=%s", err, &out)
	}
}

func TestWorkerStopWithoutAnyWorker(t *testing.T) {
	nodeDir := t.TempDir()
	var out bytes.Buffer
	if err := stopWorkerAndReport(nodeDir, filepath.Join(nodeDir, "network"), time.Second, &out); err != nil {
		t.Fatal(err)
	}
}
