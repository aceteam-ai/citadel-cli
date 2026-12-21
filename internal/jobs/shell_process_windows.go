//go:build windows

package jobs

import "os/exec"

// Native Windows workers do not register the /bin/sh handler.
func setShellProcessGroup(*exec.Cmd) {}
