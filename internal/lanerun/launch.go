package lanerun

import (
	"io"
)

// Spec is one process to start. Env is the entire environment of the child.
type Spec struct {
	Path   string
	Args   []string
	Env    []string
	Dir    string
	Stdout io.Writer
	Stderr io.Writer
}

// ExitInfo is how a process ended.
type ExitInfo struct {
	Code     int
	Signaled bool
}

// Process is a started, contained child.
type Process interface {
	// Wait blocks until the child has exited and returns how it ended.
	Wait() (ExitInfo, error)
	// Kill ends the child and every process that descends from it, including
	// ones that changed session or group or were orphaned. It is safe to call
	// more than once and after Wait.
	Kill() error
}

// Launcher starts contained processes. The production launcher is
// NewLauncher; a test may supply a fake.
type Launcher interface {
	Start(Spec) (Process, error)
}

// ResolveBinary finds name on the absolute entries of searchPath and returns
// the symlink-resolved path that must be the one executed: a regular
// executable, owned by this user or root, not writable by group or others. It
// reports false off Linux, where no run is supported.
func ResolveBinary(name, searchPath string) (string, bool) { return resolveBinary(name, searchPath) }
