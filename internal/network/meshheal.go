// internal/network/meshheal.go
// Self-healing for a stuck tsnet control/map session (issue #1497).
//
// A node can keep reporting Running/online from its local state machine while
// its coordination-server session is gone. Until a restart it never re-dials,
// so peers see it offline and `citadel status` keeps saying ONLINE. The healer
// samples the live backend, records a cross-process marker, and after a short
// stale window re-dials the control client without changing credentials.
package network

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/ipn/ipnstate"
)

// MeshHealBackend is the subset of Backend the healer needs. *NetworkServer
// satisfies it directly.
type MeshHealBackend interface {
	BackendStatus(ctx context.Context) (*ipnstate.Status, error)
	Redial(ctx context.Context) error
	Reauth(ctx context.Context, authKey string) error
}

// MeshHealerConfig configures a MeshHealer. Zero values pick the production
// defaults; tests inject clocks, short timeouts, and observability hooks.
type MeshHealerConfig struct {
	// Dir is the machine-convergent node config directory that receives the
	// marker read by `citadel status`.
	Dir string

	// Backend is the live mesh transport. Required unless Observe is set.
	Backend MeshHealBackend

	// Observe overrides Backend.Status. Test seam for a local API call that
	// blocks or returns a synthetic status.
	Observe func(ctx context.Context) (*ipnstate.Status, error)

	// PlatformHealthy gates recovery attempts. Redial and Reauth are only
	// attempted while this returns true, so a control-plane outage does not
	// make the node burn authkeys or hammer a dead API. Nil means "always
	// healthy".
	PlatformHealthy func(ctx context.Context) bool

	// Reauth fetches a fresh authkey from the platform. It is called only if
	// Redial returned an error that is not an access-denied error AND a
	// subsequent status reports NeedsLogin or an expired key. It is called at
	// most once per unhealthy streak, and never on the ordinary stale-session
	// path. Nil disables the credential fallback.
	Reauth func(ctx context.Context) (string, error)

	// Now is the clock used for the marker and backoff. Nil means time.Now.
	Now func() time.Time

	// CheckInterval is the sampling interval. Nil/zero means
	// MeshHealCheckInterval.
	CheckInterval time.Duration

	// TickTimeout bounds all backend calls made by one Tick. Nil/zero means
	// meshHealTickTimeout.
	TickTimeout time.Duration

	// Logf receives recovery decisions. Nil is a no-op.
	Logf func(format string, args ...any)
}

// MeshHealer samples one mesh session and re-dials it when it stays unhealthy.
// It is safe to drive synchronously (tests) or through Run/StartMeshHealer.
type MeshHealer struct {
	cfg           MeshHealerConfig
	checkInterval time.Duration
	tickTimeout   time.Duration
	now           func() time.Time
	logf          func(format string, args ...any)

	unhealthyFrom time.Time
	lastMapUpdate time.Time
	retryInterval time.Duration
	lastAttempt   time.Time

	// mintedThisStreak is set once Reauth has been asked for an authkey in
	// the current unhealthy streak. Only a healthy sample clears it, so a
	// Start that keeps failing cannot leave a trail of unused authkeys.
	mintedThisStreak bool

	// Counters are test/diagnostic only.
	redials int
	reauths int

	// stopping is set by Stop. Once set, Tick records no marker and makes no
	// recovery call, even if a backend call returns late.
	stopping atomic.Bool
	cancel   context.CancelFunc
	done     chan struct{}
}

// NewMeshHealer builds a healer. It performs no I/O until Tick or Run.
func NewMeshHealer(cfg MeshHealerConfig) *MeshHealer {
	h := &MeshHealer{cfg: cfg}
	h.checkInterval = cfg.CheckInterval
	if h.checkInterval <= 0 {
		h.checkInterval = MeshHealCheckInterval
	}
	h.tickTimeout = cfg.TickTimeout
	if h.tickTimeout <= 0 {
		h.tickTimeout = meshHealTickTimeout
	}
	h.now = cfg.Now
	if h.now == nil {
		h.now = time.Now
	}
	h.logf = cfg.Logf
	if h.logf == nil {
		h.logf = func(string, ...any) {}
	}
	return h
}

// StartMeshHealer launches the healer loop and returns it. It stops with ctx
// or Stop.
func StartMeshHealer(ctx context.Context, cfg MeshHealerConfig) *MeshHealer {
	h := NewMeshHealer(cfg)
	runCtx, cancel := context.WithCancel(ctx)
	h.cancel = cancel
	h.done = make(chan struct{})
	go func() {
		defer close(h.done)
		h.Run(runCtx)
	}()
	return h
}

// Stop ends a healer started with StartMeshHealer and waits for its loop to
// exit. After Stop returns, the healer writes no marker and makes no recovery
// call. The wait is bounded by meshHealStopWait because the TUN backend's
// Start takes no context and can outlive a cancel; it reports whether the
// loop exited in time. Stop is safe on a nil healer and may be called twice.
func (h *MeshHealer) Stop() bool {
	if h == nil {
		return true
	}
	h.stopping.Store(true)
	if h.cancel == nil {
		return true
	}
	h.cancel()
	select {
	case <-h.done:
		return true
	case <-time.After(meshHealStopWait):
		h.logf("mesh healer: loop still in a backend call %s after stop", meshHealStopWait)
		return false
	}
}

// stopped reports whether the healer must not act any more: Stop was called or
// the loop's context is done.
func (h *MeshHealer) stopped(ctx context.Context) bool {
	return h.stopping.Load() || ctx.Err() != nil
}

// Run samples immediately and then every check interval until ctx is done.
func (h *MeshHealer) Run(ctx context.Context) {
	ticker := time.NewTicker(h.checkInterval)
	defer ticker.Stop()

	h.Tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			h.Tick(ctx)
		}
	}
}

// Tick makes one bounded observation, records the marker, and attempts a
// re-dial if the session has been unhealthy for the full stale window. Every
// backend call runs under one TickTimeout context.
func (h *MeshHealer) Tick(ctx context.Context) {
	tickCtx, cancel := context.WithTimeout(ctx, h.tickTimeout)
	defer cancel()

	status, statusErr := h.status(tickCtx)
	if h.stopped(ctx) {
		// A status call that ended because the healer is stopping says
		// nothing about the session; record nothing.
		return
	}
	now := h.now()
	healthy := meshSessionHealthy(status, statusErr)

	if healthy {
		// A healthy sample resets both the outage window and the retry
		// backoff, so the next outage must earn a fresh stale window.
		h.unhealthyFrom = time.Time{}
		h.lastMapUpdate = now
		h.retryInterval = 0
		h.lastAttempt = time.Time{}
		h.mintedThisStreak = false
	} else if h.unhealthyFrom.IsZero() {
		h.unhealthyFrom = now
	}

	marker := MeshSessionMarker{
		LastCheckAt:     now,
		LastMapUpdateAt: h.lastMapUpdate,
		UnhealthyFrom:   h.unhealthyFrom,
		BackendState:    meshBackendState(status),
	}
	if h.cfg.Dir != "" {
		if err := RecordMeshSessionObservation(h.cfg.Dir, marker); err != nil {
			h.logf("mesh healer: record session marker: %v", err)
		}
	}

	if !healthy {
		h.recover(tickCtx, now, status, statusErr)
	}
}

func (h *MeshHealer) status(ctx context.Context) (*ipnstate.Status, error) {
	if h.cfg.Observe != nil {
		return h.cfg.Observe(ctx)
	}
	if h.cfg.Backend == nil {
		return nil, fmt.Errorf("mesh healer has no backend")
	}
	return h.cfg.Backend.BackendStatus(ctx)
}

// recover re-dials a stale session. The order is deliberate: Redial uses the
// existing node key and prefs and mints nothing. Only if that errors and the
// backend then reports NeedsLogin or an expired key do we fetch and apply a
// fresh authkey. LocalBackend.Start does not error on NeedsLogin; it parks the
// backend there, so the status must be checked after Redial rather than
// inferred from its error.
//
// Two limits keep the fallback from minting keys that can never be used: at
// most one authkey per unhealthy streak, and none when Redial was refused for
// lack of permission (for example a read-only LocalAPI connection), since
// Reauth goes through the same Start call and would be refused too.
func (h *MeshHealer) recover(ctx context.Context, now time.Time, before *ipnstate.Status, beforeErr error) {
	if h.cfg.Backend == nil || h.unhealthyFrom.IsZero() {
		return
	}
	if now.Sub(h.unhealthyFrom) < meshHealStaleAfter {
		return
	}
	if h.cfg.PlatformHealthy != nil && !h.cfg.PlatformHealthy(ctx) {
		return
	}
	if !h.lastAttempt.IsZero() && now.Sub(h.lastAttempt) < h.retryInterval {
		return
	}

	h.lastAttempt = now
	h.redials++
	err := h.cfg.Backend.Redial(ctx)
	if h.stopping.Load() {
		return
	}
	if err != nil {
		h.logf("mesh healer: redial failed: %v", err)
		// Re-observe: Redial's error does not tell us whether the node key is
		// merely stale (still Running) or genuinely needs a login. A still-
		// Running session is stale, not logged out, and must not consume an
		// authkey.
		status, statusErr := h.status(ctx)
		if status == nil {
			status, statusErr = before, beforeErr
		}
		switch {
		case h.cfg.Reauth == nil:
			// Credential fallback disabled.
		case meshRedialAccessDenied(err):
			h.logf("mesh healer: redial was refused for lack of permission; not fetching an authkey")
		case h.mintedThisStreak:
			// One authkey per unhealthy streak; wait for a healthy sample.
		case meshNeedsCredential(status, statusErr, now):
			h.mintedThisStreak = true
			key, fetchErr := h.cfg.Reauth(ctx)
			if fetchErr != nil {
				h.logf("mesh healer: fetch fresh authkey: %v", fetchErr)
			} else if key != "" {
				h.reauths++
				if reauthErr := h.cfg.Backend.Reauth(ctx, key); reauthErr != nil {
					h.logf("mesh healer: reauth failed: %v", reauthErr)
				}
			}
		}
	} else {
		h.logf("mesh healer: re-dialed control session")
	}

	if h.retryInterval == 0 {
		h.retryInterval = meshHealRetryBase
	} else {
		h.retryInterval = min(2*h.retryInterval, meshHealRetryMax)
	}
}

func meshSessionHealthy(status *ipnstate.Status, err error) bool {
	if err != nil || status == nil {
		return false
	}
	return status.BackendState == "Running" && status.Self != nil && status.Self.Online
}

func meshBackendState(status *ipnstate.Status) string {
	if status == nil {
		return ""
	}
	return status.BackendState
}

// meshNeedsCredential reports whether the backend explicitly needs a login or
// an expired key, which are the only cases where minting an authkey is
// justified. A still-Running session after a failed Redial is stale, not
// logged out, and must not consume an authkey.
func meshNeedsCredential(status *ipnstate.Status, err error, now time.Time) bool {
	if status != nil {
		if status.BackendState == "NeedsLogin" {
			return true
		}
		if status.Self != nil {
			if status.Self.Expired {
				return true
			}
			if status.Self.KeyExpiry != nil && !now.Before(*status.Self.KeyExpiry) {
				return true
			}
		}
	}
	return false
}

// meshRedialAccessDenied reports whether Redial was refused for lack of
// permission: a LocalAPI 403 (for example a read-only connection to a daemon
// this process does not operate) or an OS permission error on its socket.
// Reauth would be refused the same way, so no authkey may be fetched. This
// check can only withhold a credential, never cause one to be fetched.
func meshRedialAccessDenied(err error) bool {
	return local.IsAccessDeniedError(err) || errors.Is(err, os.ErrPermission)
}
