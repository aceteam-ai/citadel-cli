//go:build !windows

package jobs

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// setShellProcessGroup keeps descendants in the same kill scope as the shell.
func setShellProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
}
