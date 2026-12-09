package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	streamserve "github.com/aceteam-ai/citadel-cli/internal/stream/serve"
)

const (
	streamSupervisorInterval = 5 * time.Second
	streamStopGrace          = 5 * time.Second
	streamMinBackoff         = time.Second
	streamMaxBackoff         = 30 * time.Second
	streamHealthyRun         = time.Minute
)

// streamSupervisor runs `citadel stream serve` as a child of the worker. On
// every check it re-reads want: the live Streams permission plus at least one
// definition in the local store. It starts the child when wanted, restarts it
// with 1 to 30 s backoff after an exit, and stops it (SIGTERM, then SIGKILL
// after a grace period) within one check of want turning false. A child that
// misbehaves therefore never takes down the worker that would stop it.
type streamSupervisor struct {
	interval  time.Duration
	stopGrace time.Duration
	want      func() bool
	command   func() *exec.Cmd
	logf      func(string, ...any)
}

func (s *streamSupervisor) run(ctx context.Context) {
	var child *exec.Cmd
	var exited chan error
	var startedAt, nextStart time.Time
	backoff := streamMinBackoff
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	check := func() {
		want := s.want()
		if child != nil && !want {
			s.stop(child, exited)
			child, exited = nil, nil
			backoff, nextStart = streamMinBackoff, time.Time{}
			return
		}
		if child != nil || !want || time.Now().Before(nextStart) {
			return
		}
		c := s.command()
		if err := c.Start(); err != nil {
			s.logf("[stream] could not start the stream host: %v", err)
			nextStart = time.Now().Add(backoff)
			backoff = min(2*backoff, streamMaxBackoff)
			return
		}
		child, startedAt = c, time.Now()
		exited = make(chan error, 1)
		go func() { exited <- c.Wait() }()
		s.logf("[stream] stream host started (pid %d)", c.Process.Pid)
	}
	check()
	for {
		var exitCh <-chan error
		if child != nil {
			exitCh = exited
		}
		select {
		case <-ctx.Done():
			if child != nil {
				s.stop(child, exited)
			}
			return
		case <-ticker.C:
			check()
		case err := <-exitCh:
			s.logf("[stream] stream host exited: %v", err)
			if time.Since(startedAt) >= streamHealthyRun {
				backoff = streamMinBackoff
			}
			nextStart = time.Now().Add(backoff)
			backoff = min(2*backoff, streamMaxBackoff)
			child, exited = nil, nil
		}
	}
}

func (s *streamSupervisor) stop(c *exec.Cmd, exited chan error) {
	_ = c.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(s.stopGrace):
		_ = c.Process.Kill()
		<-exited
	}
	s.logf("[stream] stream host stopped")
}

// startStreamSupervisor is wired into runWork only. It is a no-op on Windows,
// where the stream host refuses to run.
func startStreamSupervisor(ctx context.Context) {
	if runtime.GOOS == "windows" {
		return
	}
	nodeDir := network.GetNodeConfigDir()
	exe, err := os.Executable()
	if err != nil {
		Log("[stream] stream supervisor disabled: %v", err)
		return
	}
	s := &streamSupervisor{
		interval:  streamSupervisorInterval,
		stopGrace: streamStopGrace,
		want: func() bool {
			return streamsAllowedIn(nodeDir) && streamserve.HasDefinitions(streamDirFor(nodeDir))
		},
		command: func() *exec.Cmd {
			c := exec.Command(exe, "stream", "serve", "--supervised")
			c.Stdout, c.Stderr = os.Stderr, os.Stderr
			c.SysProcAttr = streamChildAttr()
			return c
		},
		logf: func(format string, args ...any) { Log("%s", fmt.Sprintf(format, args...)) },
	}
	go s.run(ctx)
}
