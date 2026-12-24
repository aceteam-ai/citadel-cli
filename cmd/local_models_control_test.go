package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
)

func TestLocalModelsHoldAndReleaseThroughServedHost(t *testing.T) {
	var launches atomic.Int32
	launch := func(context.Context) (*localmodels.RunningEngine, error) {
		launches.Add(1)
		return nil, errors.New("no engine in this test")
	}
	stateDir := filepath.Join(t.TempDir(), "state", "models")
	if err := runLocalModelsControl(context.Background(), stateDir, localmodels.HostControlHold, io.Discard); !errors.Is(err, localmodels.ErrHostNotRunning) {
		t.Fatalf("hold with no host = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() {
		finished <- serveLocalModelHost(ctx, stateDir, "fixture-model", time.Hour, launch, io.Discard)
	}()
	defer func() {
		cancel()
		<-finished
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := localmodels.ReadHostState(stateDir); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("state file never published")
		}
		time.Sleep(10 * time.Millisecond)
	}
	state, err := localmodels.ReadHostState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	appKey, err := localmodels.ReadHostKey(state.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	controlKey, err := localmodels.ReadHostKey(filepath.Join(stateDir, localmodels.HostControlKeyFileName))
	if err != nil {
		t.Fatal(err)
	}
	if appKey == controlKey {
		t.Fatal("the app key can also control the host")
	}

	var out bytes.Buffer
	if err := runLocalModelsControl(context.Background(), stateDir, localmodels.HostControlHold, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "held") {
		t.Fatalf("hold output = %q", out.String())
	}
	before := launches.Load()
	status, err := localmodels.ControlHost(context.Background(), stateDir, localmodels.HostControlStatus)
	if err != nil || !status.Held || status.State != localmodels.HostUnloaded {
		t.Fatalf("status while held = %+v, %v", status, err)
	}
	out.Reset()
	if err := runLocalModelsControl(context.Background(), stateDir, localmodels.HostControlRelease, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "held") || launches.Load() != before {
		t.Fatalf("release output = %q, launches %d -> %d", out.String(), before, launches.Load())
	}
}
