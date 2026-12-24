//go:build !windows

package localmodels

import "os/exec"

// startEngine starts the engine. The managed engine ships for Windows only, so
// this path serves the fake engine in tests.
func startEngine(command *exec.Cmd) (release func(), err error) {
	return func() {}, command.Start()
}
