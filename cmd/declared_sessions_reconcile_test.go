package cmd

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
)

// The worker loop runs one pass at start, one per safety tick, and returns
// when the worker context ends. A config error never stops the loop.
func TestRunDeclaredHostReconcilePassesAtStartAndOnTick(t *testing.T) {
	var loads atomic.Int32
	reconciler := &declaredsession.HostReconciler{
		Load: func() (declaredsession.Snapshot, error) {
			loads.Add(1)
			return declaredsession.Snapshot{}, declaredsession.ErrConfig
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	tick := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		runDeclaredHostReconcile(ctx, reconciler, tick)
		close(done)
	}()
	tick <- time.Now()
	tick <- time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile loop did not stop with the worker context")
	}
	if got := loads.Load(); got < 3 {
		t.Fatalf("passes = %d, want start plus two ticks", got)
	}
	if reconciler.Last().ConfigError == nil {
		t.Fatal("config error not retained in the last pass")
	}
}
