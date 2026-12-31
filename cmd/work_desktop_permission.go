package cmd

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/heartbeat"
)

func prepareDesktopVNC(displayActive, virtualEnabled bool, startVirtual, ensurePhysical func() error) (*heartbeat.DesktopReadiness, error) {
	if !displayActive {
		if !virtualEnabled {
			return &heartbeat.DesktopReadiness{State: "no_display", Reason: "no active display; virtual desktop is off"}, errors.New("no active display; run citadel desktop virtual on to opt in")
		}
		if err := startVirtual(); err != nil {
			reason := "virtual desktop could not start"
			switch {
			case strings.Contains(err.Error(), "Xvfb missing"):
				reason = "Xvfb is not installed"
			case strings.Contains(err.Error(), "window manager missing"):
				reason = "window manager is not installed"
			case strings.Contains(err.Error(), "x11vnc missing"):
				reason = "x11vnc is not installed"
			}
			return &heartbeat.DesktopReadiness{State: "unavailable", Reason: reason}, err
		}
	} else if err := ensurePhysical(); err != nil {
		return &heartbeat.DesktopReadiness{State: "vnc_missing", Reason: "desktop VNC is unavailable"}, err
	}
	return &heartbeat.DesktopReadiness{State: "ready"}, nil
}

// workDesktopPermissionWatcher owns the Desktop bridge for one work process.
// tick is called by one goroutine. Heartbeat readers use appliedDesktop.
type workDesktopPermissionWatcher struct {
	allowed         func() bool
	ensureVNC       func() error
	stopVNC         func()
	reconcileKey    func() string
	key             string
	readiness       *atomic.Pointer[heartbeat.DesktopReadiness]
	lastError       string
	startBridge     func(context.Context, func()) error
	statusAvailable bool
	applied         *atomic.Bool
	onError         func(error)
	cancel          context.CancelFunc
	done            chan struct{}
	active          bool
}

func (w *workDesktopPermissionWatcher) appliedDesktop() bool {
	return w.applied.Load() && w.allowed()
}

func (w *workDesktopPermissionWatcher) stop() {
	w.applied.Store(false)
	if w.cancel != nil {
		w.cancel()
		<-w.done
		w.cancel = nil
		w.done = nil
	}
	w.active = false
	if w.stopVNC != nil {
		w.stopVNC()
	}
	if w.readiness != nil {
		w.readiness.Store(nil)
	}
	w.lastError = ""
}

func (w *workDesktopPermissionWatcher) tick(ctx context.Context) {
	if ctx.Err() != nil || !w.allowed() {
		w.stop()
		return
	}
	if w.active && w.reconcileKey != nil && w.key != w.reconcileKey() {
		w.stop()
	}
	if w.done != nil {
		select {
		case <-w.done:
			w.done = nil
			w.cancel = nil
			w.active = false
			if w.stopVNC != nil {
				w.stopVNC()
			}
			if w.readiness != nil {
				w.readiness.Store(nil)
			}
		default:
			return
		}
	}
	if w.active || (!w.statusAvailable && w.startBridge == nil) {
		return
	}
	if err := w.ensureVNC(); err != nil {
		w.applied.Store(false)
		if w.onError != nil && err.Error() != w.lastError {
			w.onError(err)
		}
		w.lastError = err.Error()
		return
	}
	w.lastError = ""
	if w.reconcileKey != nil {
		w.key = w.reconcileKey()
	}
	if !w.allowed() {
		return
	}
	if w.startBridge == nil {
		w.active = true
		w.applied.Store(w.statusAvailable)
		return
	}
	bridgeCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	w.cancel, w.done, w.active = cancel, done, true
	go func() {
		err := w.startBridge(bridgeCtx, func() {
			if bridgeCtx.Err() == nil && w.allowed() {
				w.applied.Store(true)
			}
		})
		w.applied.Store(false)
		if err != nil && bridgeCtx.Err() == nil && w.onError != nil {
			w.onError(err)
		}
		close(done)
	}()
}

func (w *workDesktopPermissionWatcher) run(ctx context.Context, interval time.Duration) {
	defer w.stop()
	w.tick(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.tick(ctx)
		}
	}
}
