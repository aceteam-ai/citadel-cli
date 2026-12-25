//go:build windows

package testrun

import (
	"os/exec"
	"syscall"
)

const belowNormalPriorityClass = 0x00004000

// prepareCapped starts the command in the below-normal priority class when a
// niceness is asked for; child processes inherit the class.
func prepareCapped(cmd *exec.Cmd, nice int) {
	if nice > 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: belowNormalPriorityClass}
	}
}

func applyNice(*exec.Cmd, int) {}
