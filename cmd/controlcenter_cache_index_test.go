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

	// Defers run in reverse order: this reset must come after the Init call and
	// before buildNodeJobHandlers, so it drops the store before the worker lock
	// (deferred earlier in this function) is released.
	reset := strings.Index(body, "defer jobs.ResetCacheIndexStore()")
	if reset < init {
		t.Fatal("cache index store is not reset after it is opened")
	}
	build := strings.Index(body, "handlers, _ := buildNodeJobHandlers(nodeJobOpts)")
	if build < 0 {
		t.Fatal("node job handler construction missing")
	}
	if reset > build {
		t.Fatal("cache index store reset defer is registered after buildNodeJobHandlers")
	}
}
