package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	streamserve "github.com/aceteam-ai/citadel-cli/internal/stream/serve"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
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
	// reclaim runs once before the first start. In production it stops a
	// host this worker no longer supervises (see reclaimStreamHost).
	reclaim func()
}

func (s *streamSupervisor) run(ctx context.Context) {
	if s.reclaim != nil {
		s.reclaim()
	}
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
		logf:    func(format string, args ...any) { Log("%s", fmt.Sprintf(format, args...)) },
		reclaim: func() { reclaimStreamHost(filepath.Join(streamDirFor(nodeDir), "serve.lock")) },
	}
	go s.run(ctx)
}

// reclaimStreamHost stops a live host holding the serve lock when a worker
// starts. An in-place exec restart (self-update) keeps the PID, so the old
// host neither gets a parent-death signal nor sees its parent change, and
// would otherwise hold the lock forever while every new child refuses. The
// worker owns the host while Streams is on, so a foreground host started by
// hand is stopped too. The host checkpoints on SIGTERM.
func reclaimStreamHost(lockPath string) {
	held, pid := worklock.IsHeldFile(lockPath)
	if !held || pid <= 0 || pid == os.Getpid() {
		return
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	Log("[stream] stopping a stream host this worker did not start (pid %d)", pid)
	_ = p.Signal(syscall.SIGTERM)
	deadline := time.Now().Add(streamStopGrace)
	for time.Now().Before(deadline) {
		if held, _ := worklock.IsHeldFile(lockPath); !held {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	if held, again := worklock.IsHeldFile(lockPath); held && again == pid {
		_ = p.Kill()
	}
}
