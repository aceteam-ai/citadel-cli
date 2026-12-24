package doctext

import "os/exec"

// SetChildCommandForTest replaces how the extraction child is started and
// returns a function that restores the default. It exists so tests in other
// packages can simulate a child that cannot start or misbehaves; production
// code never calls it.
func SetChildCommandForTest(fn func(path string) (*exec.Cmd, error)) (restore func()) {
	old := childCommand
	childCommand = func(path string, _ Limits) (*exec.Cmd, error) { return fn(path) }
	return func() { childCommand = old }
}
