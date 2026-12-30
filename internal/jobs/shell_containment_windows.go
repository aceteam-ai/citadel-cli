//go:build windows

package jobs

import (
	"errors"
	"io/fs"
	"os/exec"
	"sync"

	"golang.org/x/sys/windows"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// shellJobObject contains a shell job in a kill-on-close Job Object.
type shellJobObject struct {
	mu     sync.Mutex // guards job against a kill racing close
	job    windows.Handle
	killed bool
}

func openShellContainment() (shellContainment, error) { return &shellJobObject{}, nil }

func (c *shellJobObject) start(cmd *exec.Cmd) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	job, err := platform.StartInKillOnCloseJob(cmd)
	if err != nil {
		var startErr *exec.Error
		var pathErr *fs.PathError
		if errors.As(err, &startErr) || errors.As(err, &pathErr) {
			return err // the command itself could not be started
		}
		return &containmentError{err}
	}
	c.job = job
	if c.killed {
		return windows.TerminateJobObject(job, 1)
	}
	return nil
}

func (c *shellJobObject) kill() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.killed = true
	if c.job == 0 {
		return nil
	}
	return windows.TerminateJobObject(c.job, 1)
}

func (c *shellJobObject) close() error {
	err := c.kill()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.job != 0 {
		// Closing the last handle also ends anything the kill left behind.
		if closeErr := windows.CloseHandle(c.job); err == nil {
			err = closeErr
		}
		c.job = 0
	}
	return err
}
