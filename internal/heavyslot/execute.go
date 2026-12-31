package heavyslot

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// ExecOptions describes one heavy run.
type ExecOptions struct {
	Slots   Slots
	Journal Journal
	Argv    []string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
	// Signals, when set, are forwarded to the command while it runs.
	Signals <-chan os.Signal
	// OnWait is called once when every slot is held and the run is queued.
	OnWait func()
	// OnStart is called once the command has started, holding the slot.
	OnStart func()
	// Logf reports a journal write failure; the run's exit code is
	// unaffected by it.
	Logf func(format string, args ...any)
	now  func() time.Time
}

// Execute waits for a heavy slot, runs the command holding it, records the
// run and returns the command's exit code. A command killed by a signal
// returns 128 plus the signal number, as a shell does. err is set only when
// the command could not be run at all (no slot, cancelled while queued, not
// startable); the exit code is then meaningless.
func Execute(ctx context.Context, opts ExecOptions) (int, Run, error) {
	if len(opts.Argv) == 0 {
		return 0, Run{}, errors.New("heavy run needs a command")
	}
	now := opts.now
	if now == nil {
		now = time.Now
	}
	run := Run{Class: ClassHeavy, Program: ProgramName(opts.Argv[0]), QueuedAt: now().UTC()}
	held, err := opts.Slots.Acquire(ctx, opts.OnWait)
	if err != nil {
		return 0, run, err
	}
	defer held.Release()
	run.Slot = held.Slot
	run.StartedAt = now().UTC()
	run.WaitMS = held.Wait.Milliseconds()

	cmd := exec.Command(opts.Argv[0], opts.Argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = opts.Stdin, opts.Stdout, opts.Stderr
	if err := cmd.Start(); err != nil {
		return 0, run, fmt.Errorf("start %s: %w", run.Program, err)
	}
	if opts.OnStart != nil {
		opts.OnStart()
	}
	done := make(chan struct{})
	if opts.Signals != nil {
		go func() {
			for {
				select {
				case sig := <-opts.Signals:
					_ = cmd.Process.Signal(sig)
				case <-done:
					return
				}
			}
		}()
	}
	waitErr := cmd.Wait()
	close(done)
	run.EndedAt = now().UTC()
	code := exitCode(cmd.ProcessState, waitErr)
	run.ExitCode = code
	if mb, ok := peakMemoryMB(cmd.ProcessState); ok {
		run.PeakMemoryMB = &mb
		run.PeakMemorySource = peakMemorySource
	}
	if err := opts.Journal.Append(run); err != nil && opts.Logf != nil {
		opts.Logf("heavy run journal not written: %v", err)
	}
	return code, run, nil
}
