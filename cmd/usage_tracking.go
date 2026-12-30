package cmd

import (
	"context"
	"errors"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/usage"
)

// usageTracking owns a worker's usage store and the syncer goroutine that
// publishes from it (citadel-cli#2130). The syncer runs on a child of the
// worker context, and Close cancels it, waits for it to return (its final drain
// reads and marks the store) and only then closes the store, so the drain never
// runs against a closed database.
type usageTracking struct {
	store *usage.Store

	mu         sync.Mutex
	stopSyncer func()
}

func newUsageTracking(store *usage.Store) *usageTracking {
	return &usageTracking{store: store}
}

// StartSyncer runs a usage syncer over the store on a child of parent. cfg.Store
// is set to the tracked store. onErr, when set, receives any error other than
// the cancellation Close causes. A second call is ignored.
func (u *usageTracking) StartSyncer(parent context.Context, cfg usage.SyncerConfig, onErr func(error)) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stopSyncer != nil {
		return
	}
	cfg.Store = u.store
	syncer := usage.NewSyncer(cfg)
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := syncer.Start(ctx); err != nil && !errors.Is(err, context.Canceled) && onErr != nil {
			onErr(err)
		}
	}()
	var once sync.Once
	u.stopSyncer = func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

// Close stops the syncer, waits for it to exit, then closes the store.
func (u *usageTracking) Close() error {
	u.mu.Lock()
	stop := u.stopSyncer
	u.mu.Unlock()
	if stop != nil {
		stop()
	}
	return u.store.Close()
}

// openControlCenterUsage opens the control-center worker's usage store at
// dbPath and, when publishFn is set, starts its syncer on a child of ctx. The
// caller defers Close on the result.
func openControlCenterUsage(ctx context.Context, dbPath string, publishFn usage.PublishFunc, logFn func(level, msg string)) (*usageTracking, error) {
	store, err := usage.OpenStore(dbPath)
	if err != nil {
		return nil, err
	}
	tracking := newUsageTracking(store)
	if publishFn != nil {
		tracking.StartSyncer(ctx, usage.SyncerConfig{PublishFn: publishFn, LogFn: logFn}, func(err error) {
			if logFn != nil {
				logFn("warning", "usage syncer error: "+err.Error())
			}
		})
	}
	return tracking, nil
}
