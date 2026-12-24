// Package modelhost runs one local model for the current OS user: it owns the
// engine process, restarts it after a crash, stops it when idle and serves a
// stable, authenticated loopback endpoint in front of it. It needs no AceTeam
// account and never registers the model with the fabric: running a model here
// is not serving it to anyone else.
package modelhost

import (
	"context"
	"io"
	"net"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/service"
)

// DefaultIdleTimeout is how long a loaded model may go unused before its
// memory is freed. The next request loads it again.
const DefaultIdleTimeout = 30 * time.Minute

// maxCrashes is how many times in a row the engine may fail, without a stable
// run in between, before the host stops restarting it.
const maxCrashes = 3

// State is where the model is in its life.
type State string

const (
	StateUnloaded   State = "unloaded"
	StateLoading    State = "loading"
	StateReady      State = "ready"
	StateRestarting State = "restarting"
	StateFailed     State = "failed"
)

// Failure reasons reported with StateFailed.
const (
	ReasonOutOfMemory   = "out_of_memory"
	ReasonEngineStopped = "engine_stopped"
)

// EngineFunc runs the engine on a loopback port until ctx ends or the engine
// exits. It calls ready once the model answers, and returns an error from
// ready unchanged after stopping the engine.
type EngineFunc func(ctx context.Context, port int, output io.Writer, ready func() error) error

// Config describes one host. Model and Engine are required.
type Config struct {
	Model string // the served name, never a path
	// Engine starts the engine, which must accept EngineKey as its only key.
	Engine    EngineFunc
	EngineKey string
	// IdleTimeout unloads an unused model. Zero or less keeps it loaded.
	IdleTimeout time.Duration
	Output      io.Writer // engine log
	Log         func(format string, args ...any)
}

// Status is the state shown to the user, the CLI and the app.
type Status struct {
	Model           string `json:"model"`
	State           State  `json:"state"`
	Reason          string `json:"reason,omitempty"`
	ProgressPercent int    `json:"progress_percent,omitempty"`
	LoadingSeconds  int    `json:"loading_seconds,omitempty"`
	ETASeconds      int    `json:"eta_seconds,omitempty"`
}

// engineRun is one supervised stretch between a load and an unload. Callbacks
// of an older run are ignored, so a late exit cannot change a newer state.
type engineRun struct {
	cancel context.CancelFunc
	done   chan struct{}
	giveUp bool
}

// Host supervises the engine. Its methods are safe for concurrent use.
type Host struct {
	cfg   Config
	now   func() time.Time
	clock service.SupervisorClock // nil means real time

	mu        sync.Mutex
	state     State
	reason    string
	run       *engineRun
	lastDone  chan struct{} // the newest run's done, to never overlap engines
	port      int
	loadStart time.Time
	progress  int
	crashes   int
	inflight  int
	lastUse   time.Time
	closed    bool
}

// New returns a host with no model loaded.
func New(cfg Config) *Host {
	if cfg.Output == nil {
		cfg.Output = io.Discard
	}
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	return &Host{cfg: cfg, now: time.Now, state: StateUnloaded, lastUse: time.Now()}
}

// Load starts the engine unless it is already running. After a failure it is
// the explicit "try again".
func (h *Host) Load() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastUse = h.now()
	h.loadLocked()
}

func (h *Host) loadLocked() {
	if h.run != nil || h.closed {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	run := &engineRun{cancel: cancel, done: make(chan struct{})}
	previous := h.lastDone
	h.run, h.lastDone = run, run.done
	h.state, h.reason, h.crashes = StateLoading, "", 0
	h.loadStart, h.progress = h.now(), 0
	go h.supervise(ctx, run, previous)
}

// Unload stops the engine and frees its memory, waiting until it is gone.
func (h *Host) Unload() {
	h.mu.Lock()
	h.unloadLocked()
	done := h.lastDone
	h.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (h *Host) unloadLocked() {
	h.state, h.reason = StateUnloaded, ""
	if h.run != nil {
		h.run.cancel()
		h.run = nil
	}
}

func (h *Host) supervise(ctx context.Context, run *engineRun, previous <-chan struct{}) {
	defer close(run.done)
	defer run.cancel()
	if previous != nil {
		<-previous
	}
	_ = service.RunSupervisor(ctx, service.SupervisorConfig{
		Start: func() (service.SupervisedChild, error) { return h.startEngine(ctx, run), nil },
		Clock: h.clock,
		Log:   h.cfg.Log,
		GiveUp: func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return run.giveUp
		},
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.run == run {
		h.run = nil
	}
}

// engineChild is one engine process as service.RunSupervisor sees it. Stopping
// is always a kill: the engine keeps no state worth a graceful exit.
type engineChild struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (c *engineChild) Done() <-chan struct{} { return c.done }

// ExitCode is never 0: an engine that ends without being asked has failed.
func (c *engineChild) ExitCode() int    { return 1 }
func (c *engineChild) Interrupt() error { c.cancel(); return nil }
func (c *engineChild) Kill() error      { c.cancel(); return nil }

func (h *Host) startEngine(ctx context.Context, run *engineRun) *engineChild {
	ctx, cancel := context.WithCancel(ctx)
	child := &engineChild{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(child.done)
		defer cancel()
		log := &logTail{}
		var readyAt time.Time
		port, err := freeLoopbackPort()
		if err == nil {
			h.mu.Lock()
			if h.run == run {
				h.state, h.port, h.loadStart, h.progress = StateLoading, port, h.now(), 0
			}
			h.mu.Unlock()
			loading, loaded := context.WithCancel(ctx)
			go watchLoadProgress(loading, port, h.cfg.EngineKey, func(percent int) {
				h.mu.Lock()
				defer h.mu.Unlock()
				if h.run == run && h.state == StateLoading {
					h.progress = percent
				}
			})
			err = h.cfg.Engine(ctx, port, io.MultiWriter(h.cfg.Output, log), func() error {
				loaded()
				h.mu.Lock()
				defer h.mu.Unlock()
				if h.run != run {
					return context.Canceled
				}
				readyAt = h.now()
				h.state, h.lastUse = StateReady, readyAt
				return nil
			})
			loaded()
		}
		if ctx.Err() == nil {
			h.engineExited(run, err, readyAt, log)
		}
	}()
	return child
}

// engineExited decides what an unrequested exit means. Running out of memory
// while loading would repeat, so it is never retried.
func (h *Host) engineExited(run *engineRun, err error, readyAt time.Time, log *logTail) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.run != run {
		return
	}
	h.cfg.Log("model host: engine exited: %v", err)
	if !readyAt.IsZero() && h.now().Sub(readyAt) >= service.DefaultSupervisorStableAfter {
		h.crashes = 0
	}
	h.crashes++
	switch {
	case readyAt.IsZero() && log.outOfMemory():
		run.giveUp, h.state, h.reason = true, StateFailed, ReasonOutOfMemory
	case h.crashes >= maxCrashes:
		run.giveUp, h.state, h.reason = true, StateFailed, ReasonEngineStopped
	default:
		h.state = StateRestarting
	}
}

// begin admits one request. When the model is ready it returns the engine's
// port and a function to call when the request ends. Otherwise ok is false and
// status says why; an unloaded model has started to load.
func (h *Host) begin() (port int, end func(), status Status, ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastUse = h.now()
	if h.state == StateUnloaded {
		h.loadLocked()
	}
	if h.state != StateReady {
		return 0, nil, h.statusLocked(), false
	}
	h.inflight++
	return h.port, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.inflight--
		h.lastUse = h.now()
	}, h.statusLocked(), true
}

// Status reports the current state.
func (h *Host) Status() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.statusLocked()
}

func (h *Host) statusLocked() Status {
	st := Status{Model: h.cfg.Model, State: h.state, Reason: h.reason}
	if h.state == StateLoading {
		elapsed := h.now().Sub(h.loadStart)
		st.LoadingSeconds = int(elapsed.Seconds())
		st.ProgressPercent = h.progress
		if h.progress > 0 {
			st.ETASeconds = int(elapsed.Seconds() * float64(100-h.progress) / float64(h.progress))
		}
	}
	return st
}

// Run applies the idle rule until ctx ends or a failed host has gone unused,
// then stops the engine and returns. An idle model is unloaded but its host
// stays, since the next request must be able to load it again.
func (h *Host) Run(ctx context.Context) {
	defer h.close()
	tick := time.NewTicker(idleTick(h.cfg.IdleTimeout))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if h.applyIdle() {
				return
			}
		}
	}
}

func idleTick(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return time.Minute
	}
	return min(max(timeout/10, 10*time.Millisecond), 30*time.Second)
}

// applyIdle unloads a model that has not been used for the idle timeout. It
// returns true when the host itself has no reason to stay.
func (h *Host) applyIdle() (exit bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg.IdleTimeout <= 0 || h.inflight > 0 || h.now().Sub(h.lastUse) < h.cfg.IdleTimeout {
		return false
	}
	if h.state == StateReady {
		h.cfg.Log("model host: no requests for %s, freeing the model's memory", h.cfg.IdleTimeout)
		h.unloadLocked()
	}
	return h.state == StateFailed
}

func (h *Host) close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.Unload()
}

func freeLoopbackPort() (int, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}
