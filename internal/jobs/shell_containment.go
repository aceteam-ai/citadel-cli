package jobs

import "os/exec"

// shellContainment is the OS-owned container of one shell job. It holds every
// process the job starts, including a child that leaves the shell's session or
// process group, so killing it leaves none of them running.
type shellContainment interface {
	// start runs cmd inside the containment from its first instruction. An
	// error means the command never ran.
	start(cmd *exec.Cmd) error
	// kill ends every contained process. It is safe to call before start, more
	// than once, and after close.
	kill() error
	// close kills what is left, waits (bounded) for it to exit and releases the
	// containment. An error means exit could not be confirmed.
	close() error
}

// newShellContainment is openShellContainment, the platform's containment, or
// the error that makes a shell job refuse. Tests replace it.
var newShellContainment = openShellContainment

// containmentError marks a failure to contain, as opposed to a command that
// could not be started for its own reasons (for example a missing directory).
type containmentError struct{ err error }

func (e *containmentError) Error() string { return e.err.Error() }
func (e *containmentError) Unwrap() error { return e.err }
