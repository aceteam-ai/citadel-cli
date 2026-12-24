package cmd

import (
	"context"
	"os"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/procscope"
)

// Host-mode declared session reconcile (#1165 S2). declaredsession.DecideHost
// owns which declarations are started or stopped; declaredsession.Manager owns
// doing it safely. This file only wires the worker's triggers: one pass at
// worker start, then a slow safety interval. A pass never blocks startup and
// never fails the worker.

const (
	declaredHostReconcileEvery   = 2 * time.Minute
	declaredHostReconcileTimeout = 5 * time.Minute
)

// declaredHostReconcileOpen is the seam tests replace; production opens the
// node's real store and manager.
var declaredHostReconcileOpen = func(nodeDir string) (*declaredsession.HostReconciler, func() error, error) {
	store, manager, err := openDeclaredManager(nodeDir)
	if err != nil {
		return nil, nil, err
	}
	return &declaredsession.HostReconciler{Load: store.LoadConfig, Manager: manager, CurrentBoot: currentBootID}, store.Close, nil
}

func currentBootID() string {
	self, err := procscope.ObserveProcess(os.Getpid())
	if err != nil {
		return ""
	}
	return self.BootID
}

// reconcileDeclaredHostSessions starts the host reconcile loop. Callers must
// hold the single-instance worker lock so two workers never race one start.
// Root workers never launch harnesses (the manager also refuses).
func reconcileDeclaredHostSessions(ctx context.Context, nodeDir string) {
	if os.Geteuid() == 0 {
		return
	}
	if _, err := declaredsession.LoadConfig(nodeDir); err != nil {
		return // no sessions.yaml (or not Linux): nothing to converge
	}
	reconciler, closeStore, err := declaredHostReconcileOpen(nodeDir)
	if err != nil {
		Debug("declared sessions: reconcile skipped: %v", err)
		return
	}
	go func() {
		ticker := time.NewTicker(declaredHostReconcileEvery)
		defer ticker.Stop()
		defer closeStore()
		runDeclaredHostReconcile(ctx, reconciler, ticker.C)
	}()
}

func runDeclaredHostReconcile(ctx context.Context, reconciler *declaredsession.HostReconciler, tick <-chan time.Time) {
	for {
		passCtx, cancel := context.WithTimeout(ctx, declaredHostReconcileTimeout)
		logDeclaredHostPass(reconciler.Pass(passCtx))
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
	}
}

func logDeclaredHostPass(pass declaredsession.HostPass) {
	if pass.ConfigError != nil {
		Log("declared sessions: config_error, keeping last-known-good sessions untouched: %v", pass.ConfigError)
		return
	}
	for _, o := range pass.Outcomes {
		switch {
		case o.Action != declaredsession.HostActionNone && o.Err != nil:
			Log("declared session %s: %s refused (%s): %v", o.Name, o.Action, o.Classification, o.Err)
		case o.Action != declaredsession.HostActionNone:
			Log("declared session %s: %s (%s)", o.Name, o.Action, o.Classification)
		case o.Err != nil:
			Debug("declared session %s: %s: %v", o.Name, o.Classification, o.Err)
		}
	}
}
