//go:build unix

package acpsession

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// NewStarter returns the process starter. It is separate from the one-shot
// launcher in internal/lanerun on purpose: that launcher owns the stdio of a
// run and kills every non-exempt descendant of this whole process, which a
// long-lived session with restarts cannot share. This one gives the child its
// own process group, hands the caller both pipe ends, signals only that group
// (TERM, then KILL on request, and a final KILL of the group as soon as the
// leader is reaped) and drops stderr. A descendant that leaves the
// group with setsid is not contained; the quarantine that would contain it
// (cgroup, separate OS identity) is not part of this slice.
func NewStarter() (Starter, error) { return unixStarter{}, nil }

type unixStarter struct{}

func (unixStarter) Start(s Spec) (Proc, error) {
	cmd := exec.Command(s.Path, s.Args...)
	cmd.Env = s.Env
	cmd.Dir = s.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		_ = inR.Close()
		_ = inW.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, nil
	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{inR, inW, outR, outW} {
			_ = f.Close()
		}
		return nil, err
	}
	_ = inR.Close()
	_ = outW.Close()
	p := &unixProc{cmd: cmd, in: inW, out: outR, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		// The leader is reaped: kill whatever it left in its group now, while
		// the group id cannot have been reused (a group that still has a member
		// keeps its id), and never signal the group again after this.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		var ee *exec.ExitError
		switch {
		case errors.As(err, &ee):
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				p.exit = ExitInfo{Code: -1, Signaled: true}
			} else {
				p.exit = ExitInfo{Code: ee.ExitCode()}
			}
		case err != nil:
			p.exit = ExitInfo{Code: -1}
		}
		close(p.done)
	}()
	return p, nil
}

type unixProc struct {
	cmd  *exec.Cmd
	in   *os.File
	out  *os.File
	done chan struct{}
	exit ExitInfo
	mu   sync.Mutex
}

func (p *unixProc) Stdin() io.WriteCloser { return p.in }
func (p *unixProc) Stdout() io.ReadCloser { return p.out }
func (p *unixProc) Done() <-chan struct{} { return p.done }
func (p *unixProc) Exit() ExitInfo        { <-p.done; return p.exit }

// signal sends sig to the child's process group while the leader has not been
// reaped. Once it has, the group was swept by the wait goroutine and a later
// signal could reach an unrelated process, so this does nothing.
func (p *unixProc) signal(sig syscall.Signal) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.done:
		return nil
	default:
	}
	pid := p.cmd.Process.Pid
	if err := syscall.Kill(-pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func (p *unixProc) Terminate() error { return p.signal(syscall.SIGTERM) }
func (p *unixProc) Kill() error      { return p.signal(syscall.SIGKILL) }
