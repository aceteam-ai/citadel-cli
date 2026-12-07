// cmd/controlcenter_cache_index_test.go
//
// aceteam-ai/citadel-cli#2229: a control-center worker must open the cache
// index store after taking the worker lock and drop it again when that run
// ends, so MODEL_CACHE_PULL records the entry a repo-id SERVICE_START resolves
// through -- the same behavior `citadel work` gets from runWork.
package cmd

import (
	"os"
	"strings"
	"testing"
)

func TestControlCenterWorkerOpensAndResetsCacheIndexStore(t *testing.T) {
	source, err := os.ReadFile("controlcenter.go")
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(source), "func runTUIWorker(")
	if start < 0 {
		t.Fatal("worker entrypoint missing")
	}
	body := string(source[start:])
	end := strings.Index(body, "\n}\n")
	if end < 0 {
		t.Fatal("worker body missing")
	}
	body = body[:end]

	// The monitor-only branch returns before any store is opened.
	monitor := strings.Index(body, "return runControlCenterWorkerMonitor(")
	if monitor < 0 {
		t.Fatal("held-worker monitor branch missing")
	}
	init := strings.Index(body, "jobs.InitCacheIndexStore(")
	if init < 0 {
		t.Fatal("runTUIWorker no longer opens the cache index store")
	}
	if init < monitor {
		t.Fatal("cache index store is opened before the monitor-only branch returns")
	}

	// The store must be dropped before the worker lock is released. That cannot
	// be checked by source order here: runWorkerWithAutoUpdater releases the
	// lock internally (before returning to runTUIWorker), so a deferred reset in
	// this function would run too late. The reset is therefore wired into the
	// auto-updater's afterCancel hook, which runs before that release.
	// TestAfterCancelRunsBeforeWorkerLockRelease pins the ordering.
	if strings.Contains(body, "defer jobs.ResetCacheIndexStore()") {
		t.Fatal("runTUIWorker defers the cache index reset: it would run after runWorkerWithAutoUpdater already released the worker lock")
	}
	if !strings.Contains(body, "afterCancel: jobs.ResetCacheIndexStore") {
		t.Fatal("runTUIWorker does not reset the cache index via the afterCancel hook")
	}

	// The store must still be opened before the node job handlers are built, so
	// every handler this run dispatches sees it already initialized.
	build := strings.Index(body, "handlers, _ := buildNodeJobHandlers(nodeJobOpts)")
	if build < 0 {
		t.Fatal("node job handler construction missing")
	}
	if init > build {
		t.Fatal("cache index store is opened after buildNodeJobHandlers")
	}
}
