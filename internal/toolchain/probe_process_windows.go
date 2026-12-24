//go:build windows

package toolchain

import (
	"os/exec"
	"time"
)

func configureProbeCommand(command *exec.Cmd) {
	command.WaitDelay = time.Second
}
