package jobs

import (
	"os"
	"os/exec"
	"sync/atomic"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/doctext"
)

// TestMain lets the test binary act as the PDF extraction child, which the
// indexer starts by re-executing os.Executable.
func TestMain(m *testing.M) {
	doctext.RunChildIfRequested()
	gpuComputeCapsFn = func() []string { return nil } // never query this machine's GPU
	engineCacheBaseFn = func() string { return "" }   // never create dirs under the real home
	// Tests of the gate and of command execution must run where the platform
	// cannot contain a job (macOS, an undelegated CI cgroup). The containment
	// itself is tested against openShellContainment, never against this stand-in.
	if c, err := openShellContainment(); err != nil {
		newShellContainment = func() (shellContainment, error) { return &uncontainedForTest{}, nil }
	} else {
		_ = c.close()
	}
	os.Exit(m.Run())
}

// uncontainedForTest runs the command directly and kills only the shell.
type uncontainedForTest struct{ cmd atomic.Pointer[exec.Cmd] }

func (c *uncontainedForTest) start(cmd *exec.Cmd) error {
	err := cmd.Start()
	if err == nil {
		c.cmd.Store(cmd)
	}
	return err
}

func (c *uncontainedForTest) kill() error {
	if cmd := c.cmd.Load(); cmd != nil {
		return cmd.Process.Kill()
	}
	return nil
}

func (c *uncontainedForTest) close() error { return nil }
