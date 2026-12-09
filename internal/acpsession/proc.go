package acpsession

import "io"

// Spec is one child to start. Env is its entire environment.
type Spec struct {
	Path string
	Args []string
	Env  []string
	Dir  string
}

// ExitInfo is how a child ended.
type ExitInfo struct {
	Code     int
	Signaled bool
}

// Proc is a started child with its stdio ends.
type Proc interface {
	Stdin() io.WriteCloser
	Stdout() io.ReadCloser
	// Done is closed once the child has exited; Exit is valid after that.
	Done() <-chan struct{}
	Exit() ExitInfo
	// Terminate asks the child and its process group to stop.
	Terminate() error
	// Kill ends the child and its process group without asking.
	Kill() error
}

// Starter starts children. The production starter is NewStarter; a test may
// supply a fake.
type Starter interface {
	Start(Spec) (Proc, error)
}
