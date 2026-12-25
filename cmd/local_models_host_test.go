package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/spf13/cobra"
)

const (
	hostHelperDir  = "CITADEL_TEST_MODEL_HOST_DIR"
	hostHelperFile = "CITADEL_TEST_MODEL_HOST_FILE"
)

// TestLocalModelsHostHelper is the detached host process of the tests below:
// the real serveLocalModelHost over a fake engine. A model whose name contains
// "broken" never loads.
func TestLocalModelsHostHelper(t *testing.T) {
	dir := os.Getenv(hostHelperDir)
	if dir == "" {
		t.Skip("helper process only")
	}
	model := os.Getenv(hostHelperFile)
	launch := func(context.Context, func(int)) (*localmodels.RunningEngine, error) {
		if strings.Contains(model, "broken") {
			return nil, &localmodels.EngineLaunchError{Err: errors.New("exit status 1"), Log: "unable to allocate CUDA0 buffer"}
		}
		server := httptest.NewServer(fakeChatEngine("engine-key"))
		done := make(chan struct{})
		var once sync.Once
		return &localmodels.RunningEngine{Port: server.Listener.Addr().(*net.TCPAddr).Port, Key: "engine-key", Done: done,
			Stop: func() { once.Do(func() { server.Close(); close(done) }) }}, nil
	}
	alias, err := localmodels.ModelAliasForFile(model)
	if err != nil {
		t.Fatal(err)
	}
	// The bound keeps a helper from outliving a failed test run.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := serveLocalModelHost(ctx, dir, alias, time.Minute, launch, os.Stderr); err != nil {
		t.Fatal(err)
	}
}

func fakeChatEngine(key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"hello from the host"}}]}`+"\n\ndata: [DONE]\n\n")
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"hello from the host"}}]}`)
	})
}

type hostFixture struct {
	dir    string
	spawns int
}

// newHostFixture isolates the model host state and replaces the detached start.
func newHostFixture(t *testing.T) *hostFixture {
	t.Helper()
	f := &hostFixture{}
	state := filepath.Join(t.TempDir(), "local")
	oldState, oldResolve, oldSpawn := localStateDir, resolveLocalModelServe, spawnModelHost
	oldJSON, oldIdle := localModelsStatusJSON, localModelsIdleTimeout
	localStateDir = func() string { return state }
	f.dir = modelHostDir()
	resolveLocalModelServe = func(_ *cobra.Command, file string) (string, string, string, error) {
		path, err := filepath.Abs(file)
		if err != nil {
			return "", "", "", err
		}
		alias, err := localmodels.ModelAliasForFile(path)
		return path, alias, "llama-server", err
	}
	spawnModelHost = func(dir string, kept localmodels.KeptModel) error {
		f.spawns++
		// "citadel" in argv is how the lock's holder check knows the process.
		helper := exec.Command(os.Args[0], "-test.run=^TestLocalModelsHostHelper$", "--", "citadel-model-host")
		helper.Env = append(os.Environ(), hostHelperDir+"="+dir, hostHelperFile+"="+kept.Path)
		log, err := openBackgroundLog(modelHostLogPath(dir))
		if err != nil {
			return err
		}
		defer log.Close()
		helper.Stdout, helper.Stderr = log, log
		if err := helper.Start(); err != nil {
			return err
		}
		exited := make(chan struct{})
		go func() { _ = helper.Wait(); close(exited) }()
		t.Cleanup(func() { _ = helper.Process.Kill(); <-exited })
		return nil
	}
	localModelsStatusJSON, localModelsIdleTimeout = false, localmodels.DefaultHostIdleTimeout
	t.Cleanup(func() {
		localStateDir, resolveLocalModelServe, spawnModelHost = oldState, oldResolve, oldSpawn
		localModelsStatusJSON, localModelsIdleTimeout = oldJSON, oldIdle
	})
	return f
}

func runHostCommand(t *testing.T, command *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetContext(t.Context())
	defer command.SetOut(nil)
	err := command.RunE(command, args)
	return out.String(), err
}

func (f *hostFixture) waitState(t *testing.T, want string) *localmodels.HostConnection {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		connection, err := localmodels.FindHost(f.dir)
		if err == nil && connection != nil {
			if st, err := connection.Status(t.Context()); err == nil && st.State == want {
				return connection
			}
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(modelHostLogPath(f.dir))
			t.Fatalf("the host never became %s: %v\n%s", want, err, log)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLocalModelsHostCommandsAreRegistered(t *testing.T) {
	for name, want := range map[string]*cobra.Command{
		"serve": localModelsServeCmd, "start": localModelsStartCmd, "stop": localModelsStopCmd,
		"unload": localModelsUnloadCmd, "status": localModelsStatusCmd,
	} {
		if got, _, err := rootCmd.Find([]string{"local", "models", name}); err != nil || got != want {
			t.Errorf("local models %s resolved to %v, %v", name, got, err)
		}
		if !isLocalModeCommand(want) {
			t.Errorf("local models %s would run the online startup hooks", name)
		}
	}
}

func TestLocalModelsHostStartStatusUnloadStop(t *testing.T) {
	f := newHostFixture(t)
	out, err := runHostCommand(t, localModelsStartCmd, "Example-7B.gguf")
	if err != nil {
		t.Fatal(err)
	}
	connection := f.waitState(t, localmodels.HostReady)
	if !strings.Contains(out, connection.BaseURL()+"/v1") || strings.Contains(out, connection.Key) ||
		strings.Contains(out, connection.ControlToken) {
		t.Fatalf("start printed %q", out)
	}
	if connection.PID == os.Getpid() {
		t.Fatal("the host is not a separate process")
	}
	// The same model again is success, without a second host.
	if _, err := runHostCommand(t, localModelsStartCmd, "Example-7B.gguf"); err != nil || f.spawns != 1 {
		t.Fatalf("second start = %v, spawns = %d", err, f.spawns)
	}
	if _, err := runHostCommand(t, localModelsStartCmd, "other.gguf"); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("starting another model = %v", err)
	}
	localModelsStatusJSON = true
	out, err = runHostCommand(t, localModelsStatusCmd)
	var report map[string]any
	if err != nil || json.Unmarshal([]byte(out), &report) != nil || report["running"] != true ||
		report["model"] != "Example-7B" || report["state"] != "ready" {
		t.Fatalf("status = %s, %v", out, err)
	}
	if strings.Contains(out, connection.Key) || strings.Contains(out, connection.ControlToken) {
		t.Fatal("status printed a credential")
	}
	localModelsStatusJSON = false
	if _, err := runHostCommand(t, localModelsUnloadCmd); err != nil {
		t.Fatal(err)
	}
	if out, err = runHostCommand(t, localModelsStatusCmd); err != nil || !strings.Contains(out, "unloaded") {
		t.Fatalf("status after unload = %q, %v", out, err)
	}
	if out, err = runHostCommand(t, localModelsStopCmd); err != nil || !strings.Contains(out, "Stopped Example-7B") {
		t.Fatalf("stop = %q, %v", out, err)
	}
	if pid := localmodels.HostPID(f.dir); pid != 0 {
		t.Fatalf("host %d still holds the lock after stop", pid)
	}
	if out, err = runHostCommand(t, localModelsStatusCmd); err != nil || !strings.Contains(out, "No local model") {
		t.Fatalf("status after stop = %q, %v", out, err)
	}
}

func TestLocalModelsHostStopsForAnInstaller(t *testing.T) {
	f := newHostFixture(t)
	if _, err := runHostCommand(t, localModelsStartCmd, "a.gguf"); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second call finds nothing to stop
		if err := stopModelHostForReplace(t.Context(), f.dir, io.Discard); err != nil {
			t.Fatal(err)
		}
		if localmodels.HostPID(f.dir) != 0 {
			t.Fatal("the host still runs")
		}
	}
}

func TestLocalModelsHostReplacesAFailedModel(t *testing.T) {
	f := newHostFixture(t)
	if _, err := runHostCommand(t, localModelsStartCmd, "broken.gguf"); err != nil {
		t.Fatal(err)
	}
	f.waitState(t, localmodels.HostFailed)
	if out, err := runHostCommand(t, localModelsStatusCmd); err != nil || !strings.Contains(out, "Not enough memory") {
		t.Fatalf("status = %q, %v", out, err)
	}
	if _, err := runHostCommand(t, localModelsStartCmd, "small.gguf"); err != nil {
		t.Fatal(err)
	}
	if c := f.waitState(t, localmodels.HostReady); c.Model != "small" {
		t.Fatalf("running model = %s", c.Model)
	}
}
