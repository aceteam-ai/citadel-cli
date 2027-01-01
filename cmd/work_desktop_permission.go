package cmd

import (
	"context"
	"sync/atomic"
	"time"
)

// workDesktopPermissionWatcher owns the Desktop bridge for one work process.
// tick is called by one goroutine. Heartbeat readers use appliedDesktop.
type workDesktopPermissionWatcher struct {
	allowed         func() bool
	ensureVNC       func() error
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
}

func (w *workDesktopPermissionWatcher) tick(ctx context.Context) {
	if ctx.Err() != nil || !w.allowed() {
		w.stop()
		return
	}
	if w.done != nil {
		select {
		case <-w.done:
			w.done = nil
			w.cancel = nil
			w.active = false
		default:
			return
		}
	}
	if w.active || (!w.statusAvailable && w.startBridge == nil) {
		return
	}
	if err := w.ensureVNC(); err != nil {
		w.applied.Store(false)
		if w.onError != nil {
			w.onError(err)
		}
		return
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
