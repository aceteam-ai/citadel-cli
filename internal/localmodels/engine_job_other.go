//go:build !windows

package localmodels

import "os/exec"

func hideEngineWindow(*exec.Cmd) {}

// startEngineConfined starts the engine as a plain child. The managed host is
// Windows only today; this path exists for tests with a fake engine.
func startEngineConfined(command *exec.Cmd) (kill func(), release func(), err error) {
	if err := command.Start(); err != nil {
		return nil, nil, err
	}
	return func() { _ = command.Process.Kill() }, func() {}, nil
}
