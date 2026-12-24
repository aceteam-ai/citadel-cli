//go:build windows

package localmodels

import (
	"os/exec"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"golang.org/x/sys/windows"
)

// startEngine starts the engine inside a kill-on-close job, so the engine and
// anything it starts end with this process, however this process ends.
// release closes the job and must run only after the engine was waited for.
func startEngine(command *exec.Cmd) (release func(), err error) {
	job, err := platform.StartInKillOnCloseJob(command)
	if err != nil {
		return nil, err
	}
	return func() { _ = windows.CloseHandle(job) }, nil
}
