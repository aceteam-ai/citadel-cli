package meshengine

import (
	"errors"
	"maps"
	"runtime/debug"
	"sync"

	"tailscale.com/feature/buildfeatures"
	"tailscale.com/health"
	"tailscale.com/ipn"
	"tailscale.com/tsconst"
)

const (
	StateEnrolling       = "enrolling"
	StateConnected       = "connected"
	StateNodeUnreachable = "node unreachable"
	StateOffline         = "offline"
	StateRevoked         = "revoked"
)

var processSession sync.Mutex

// Engine is a single session. Create another Engine after Stop, including after
// a failed Start. The dedicated mobile Go runtime permits one active session.
type Engine struct {
	op                                     sync.Mutex
	mu                                     sync.Mutex
	cbMu                                   sync.Mutex
	callbacks                              Callbacks
	controlURL                             string
	policy                                 *policy
	tun                                    *packetTUN
	core                                   sessionCore
	factory                                func(*Engine) (sessionCore, error)
	started, ended, revoked                bool
	backendRunning, routesReady, reachable bool
	healthOffline                          bool
	state                                  string
	previousLimit                          int64
	ownsRuntime                            bool
	cleanupPending                         bool
}

type sessionCore interface {
	start(joinKey string) error
	close()
}

// New snapshots approvals; later Config changes do not widen an active session.
func New(config *Config, callbacks Callbacks) (*Engine, error) {
	if config == nil || callbacks == nil {
		return nil, errors.New("config and callbacks are required")
	}
	config.mu.Lock()
	defer config.mu.Unlock()
	if len(config.peers) == 0 {
		return nil, errors.New("at least one approved peer is required")
	}
	e := &Engine{callbacks: callbacks, controlURL: config.controlURL, policy: newPolicy(maps.Clone(config.peers)), state: StateOffline}
	e.factory = newCore
	return e, nil
}

func safeBuild() bool {
	return !buildfeatures.HasPeerAPIServer && !buildfeatures.HasLogTail && !buildfeatures.HasNetLog && !buildfeatures.HasDNS
}

// Start passes the join key directly to the in-memory control client. It is not
// retained in Config, preferences, state files, logs, errors or callbacks.
// Successful return means enrollment started, not that a pinned probe succeeded.
func (e *Engine) Start(joinKey string) error {
	e.op.Lock()
	defer e.op.Unlock()
	e.mu.Lock()
	if e.tun != nil || e.ended {
		e.mu.Unlock()
		return ErrClosed
	}
	e.mu.Unlock()
	if !safeBuild() {
		return errors.New("mobile build requires ts_omit_peerapiserver,ts_omit_logtail,ts_omit_netlog,ts_omit_dns")
	}
	if joinKey == "" {
		return errors.New("join key is required")
	}
	if !processSession.TryLock() {
		return errors.New("another mobile mesh session is active")
	}
	e.previousLimit = debug.SetMemoryLimit(MemoryLimit)
	e.ownsRuntime = true
	e.mu.Lock()
	e.started = true
	e.tun = newTUN()
	e.mu.Unlock()
	e.emit()
	core, err := e.factory(e)
	if err == nil {
		e.core = core
		err = core.start(joinKey)
	}
	if err != nil {
		_ = e.finish(false)
		// Core and control errors can contain enrollment material. Keep the public
		// error independent of upstream diagnostics.
		return errors.New("mesh enrollment failed")
	}
	return nil
}

// Stop drains queues, closes sockets and clears platform routes. It is idempotent.
func (e *Engine) Stop() error { e.op.Lock(); defer e.op.Unlock(); return e.finish(false) }

// Revoke closes the session and prevents reuse. Enrollment must approve a new one.
func (e *Engine) Revoke() error { e.op.Lock(); defer e.op.Unlock(); return e.finish(true) }

func (e *Engine) finish(revoke bool) error {
	e.mu.Lock()
	if e.ended {
		e.revoked = e.revoked || revoke
		e.mu.Unlock()
		e.emit()
		if e.cleanupPending {
			return e.clearRoutes()
		}
		return nil
	}
	e.ended = true
	e.revoked = e.revoked || revoke
	t := e.tun
	e.mu.Unlock()
	if t != nil {
		t.Close()
	} // releases blocked platform and engine I/O first
	if e.core != nil {
		e.core.close()
		e.core = nil
	}
	var routeErr error
	if t != nil {
		routeErr = e.clearRoutes()
	}
	e.policy.close()
	if e.ownsRuntime {
		debug.SetMemoryLimit(e.previousLimit)
		e.ownsRuntime = false
		processSession.Unlock()
	}
	e.emit()
	return routeErr
}

func (e *Engine) clearRoutes() error {
	e.cleanupPending = e.callbacks.SetRoutes("", "") != nil
	if e.cleanupPending {
		return errors.New("clear platform tunnel settings failed")
	}
	return nil
}

// ReportReachable is called after the platform's pinned target probe. A backend
// Running notification alone never claims that the approved target is reachable.
func (e *Engine) ReportReachable(reachable bool) {
	e.mu.Lock()
	if !e.ended {
		e.reachable = reachable && e.backendRunning && e.routesReady && !e.healthOffline
	}
	e.mu.Unlock()
	e.emit()
}

func (e *Engine) State() string { e.mu.Lock(); defer e.mu.Unlock(); return e.state }

func (e *Engine) emit() {
	e.cbMu.Lock()
	defer e.cbMu.Unlock()
	e.mu.Lock()
	s := StateOffline
	switch {
	case e.revoked:
		s = StateRevoked
	case e.ended || e.healthOffline:
		s = StateOffline
	case e.backendRunning && e.routesReady && e.reachable:
		s = StateConnected
	case e.backendRunning:
		s = StateNodeUnreachable
	case e.started:
		s = StateEnrolling
	}
	changed := e.state != s
	e.state = s
	e.mu.Unlock()
	if changed {
		e.callbacks.OnState(s)
	}
}

func (e *Engine) notify(n ipn.Notify) {
	e.mu.Lock()
	if e.ended || e.revoked {
		e.mu.Unlock()
		return
	}
	revokeNow := false
	if n.Health != nil {
		_, removed := n.Health.Warnings[tsconst.HealthWarnableNodeRemoved]
		if removed {
			e.revoked = true
			revokeNow = true
		}
		e.healthOffline = false
		for _, code := range []string{tsconst.HealthWarnableNetworkStatus, tsconst.HealthWarnableNotInMapPoll, tsconst.HealthWarnableMapResponseTimeout, tsconst.HealthWarnableTLSConnectionFailed} {
			if _, unhealthy := n.Health.Warnings[health.WarnableCode(code)]; unhealthy {
				e.healthOffline = true
			}
		}
		if e.healthOffline {
			e.reachable = false
		}
	}
	if n.State != nil {
		e.backendRunning = *n.State == ipn.Running
		if !e.backendRunning {
			e.reachable = false
		}
		switch *n.State {
		case ipn.Stopped, ipn.NoState:
			e.started = false
		default:
			e.started = true
		}
	}
	if n.ErrMessage != nil {
		e.backendRunning = false
		e.started = false
		e.reachable = false
	}
	e.mu.Unlock()
	e.emit()
	if revokeNow {
		go func() { _ = e.Revoke() }()
	}
}

// WritePacket copies one outbound IP packet. ErrWouldBlock means the platform
// must stop reading its TUN until the core catches up. The caller retains bytes.
func (e *Engine) WritePacket(packet []byte) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.tun
	if t == nil || e.ended || e.revoked {
		return ErrClosed
	}
	if !e.backendRunning || !e.routesReady || e.healthOffline {
		return ErrDenied
	}
	if !e.policy.allow(packet, true) {
		return ErrDenied
	}
	return t.out.put(packet, false)
}

// ReadPacket blocks for one inbound IP packet. Stop releases blocked reads.
// Supply an MTU-sized buffer; a short buffer leaves the queued packet intact.
func (e *Engine) ReadPacket(buffer []byte) (int, error) {
	e.mu.Lock()
	t, closed := e.tun, e.ended || e.revoked
	e.mu.Unlock()
	if t == nil || closed {
		return 0, ErrClosed
	}
	return t.in.get(buffer)
}

func (e *Engine) canForward() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.ended && !e.revoked && !e.healthOffline && e.backendRunning && e.routesReady
}
