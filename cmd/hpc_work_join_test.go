package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/hpc"
	"github.com/aceteam-ai/citadel-cli/internal/network"
)

// newHPCWorkProcessFixture builds the job layout and fake API that
// runHPCWorkProcess needs, confining all platform state to the test's TempDir.
func newHPCWorkProcessFixture(t *testing.T) hpc.Layout {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(api.Close)

	root := t.TempDir()
	layout := hpc.Layout{
		Root: root, JobID: "5",
		ConfigDir: filepath.Join(root, "config"), HomeDir: filepath.Join(root, "home"),
		NodeDir: filepath.Join(root, "node"), MachineDir: filepath.Join(root, "machine"),
		WorkspaceDir: filepath.Join(root, "workspace"),
	}
	for _, d := range append(layout.Dirs(), filepath.Join(layout.NodeDir, "network")) {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := "device_api_token: tok\napi_base_url: " + api.URL + "\norg_id: org-1\nfabric_node_id: " + testHPCNodeID + "\n"
	if err := os.WriteFile(filepath.Join(layout.NodeDir, "config.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	restore, err := network.OverrideStateDirectoriesForTesting(layout.NodeDir, layout.MachineDir)
	if err != nil {
		t.Fatal(err)
	}
	origDirFn := nodeConfigDirFn
	nodeConfigDirFn = func() string { return layout.NodeDir }
	t.Setenv("HOME", layout.HomeDir)
	t.Cleanup(func() {
		nodeConfigDirFn = origDirFn
		if err := restore(); err != nil {
			t.Error(err)
		}
	})
	return layout
}

// TestHPCWorkProcessJoinsBackgroundLoops fails if the heartbeat publisher or
// usage syncer goroutine outlives runHPCWorkProcess. Both loops are wrapped so
// they linger briefly past cancellation; the worker must join them (and close
// the usage store) before returning.
func TestHPCWorkProcessJoinsBackgroundLoops(t *testing.T) {
	layout := newHPCWorkProcessFixture(t)

	var running atomic.Int32
	bothStarted := make(chan struct{})
	opts := hpcWorkOptions{
		background: func(run func()) {
			if running.Add(1) == 2 {
				close(bothStarted)
			}
			defer running.Add(-1)
			run()
			time.Sleep(500 * time.Millisecond)
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- runHPCWorkProcess(ctx, layout, opts) }()
	select {
	case <-bothStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat publisher and usage syncer did not both start")
	}
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runHPCWorkProcess: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runHPCWorkProcess did not stop")
	}
	if got := running.Load(); got != 0 {
		t.Fatalf("%d background loop(s) still running after runHPCWorkProcess returned", got)
	}
}
