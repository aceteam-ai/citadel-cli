//go:build windows

// internal/update/restart_windows.go
// Clean self-restart for Windows after an in-place binary swap.
//
// Windows does not support execve(2), and running executables are file-locked,
// so the swap uses the rename workaround in atomicReplaceWindows. To pick up
// the new binary the process exits and something relaunches it.
// windowsRestartAction decides who:
//   - as a Windows service (SetServiceControlManaged), exit with
//     ServiceRestartExitCode without reporting a stop; the Service Control
//     Manager runs the restart recovery action that install configures;
//   - under the per-user supervisor (`citadel work --background`), exit with
//     SupervisorRestartExitCode and the supervisor relaunches the installed
//     binary (SetSupervisedRestart);
//   - in the foreground, with nothing to relaunch it, spawn a detached copy.
package update

import (
	"os"
	"os/exec"
)

// restartProcess relaunches the agent onto the new binary. On success this
// call does not return.
func restartProcess(reason string) error {
	runBeforeRestart(reason)
	switch windowsRestartAction(restartBySupervisor(), ServiceControlManaged()) {
	case restartExitForService:
		os.Exit(ServiceRestartExitCode)
		return nil
	case restartExitForSupervisor:
		os.Exit(SupervisorRestartExitCode)
		return nil
	}
	path, err := GetCurrentBinaryPath()
	if err != nil {
		os.Exit(0)
		return nil
	}

	cmd := exec.Command(path, os.Args[1:]...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		os.Exit(0)
		return nil
	}

	// Detach and exit so the old image releases any locks; the new process
	// continues on the updated binary.
	_ = cmd.Process.Release()
	os.Exit(0)
	return nil // unreachable
}
