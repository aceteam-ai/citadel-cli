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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/gateway"
	"github.com/aceteam-ai/citadel-cli/internal/localchat"
	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/service"
	"github.com/aceteam-ai/citadel-cli/internal/status"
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
	dir       string
	spawns    int
	autostart service.UserAutostartStatus
	enrolled  bool
	enableErr error
}

// newHostFixture isolates the model host state and replaces the detached start,
// the sign-in entry and the enrollment check.
func newHostFixture(t *testing.T) *hostFixture {
	t.Helper()
	f := &hostFixture{}
	state := filepath.Join(t.TempDir(), "local")
	oldState, oldResolve, oldSpawn := localStateDir, resolveLocalModelServe, spawnModelHost
	oldStatus, oldEnable, oldDisable, oldEnrolled := userAutostartStatus, enableModelSignIn, disableModelSignIn, pcIsEnrolled
	oldKeep, oldJSON, oldIdle := localModelsKeep, localModelsStatusJSON, localModelsIdleTimeout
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
	userAutostartStatus = func(string) (service.UserAutostartStatus, error) { return f.autostart, nil }
	enableModelSignIn = func(string) error {
		if f.enableErr == nil {
			f.autostart = service.UserAutostartStatus{Set: true, PointsAtThis: true}
		}
		return f.enableErr
	}
	disableModelSignIn = func() error { f.autostart = service.UserAutostartStatus{}; return nil }
	pcIsEnrolled = func() bool { return f.enrolled }
	localModelsKeep, localModelsStatusJSON, localModelsIdleTimeout = false, false, localmodels.DefaultHostIdleTimeout
	t.Cleanup(func() {
		localStateDir, resolveLocalModelServe, spawnModelHost = oldState, oldResolve, oldSpawn
		userAutostartStatus, enableModelSignIn, disableModelSignIn, pcIsEnrolled = oldStatus, oldEnable, oldDisable, oldEnrolled
		localModelsKeep, localModelsStatusJSON, localModelsIdleTimeout = oldKeep, oldJSON, oldIdle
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
	if keep := localModelsStartCmd.Flags().Lookup("keep"); keep == nil || keep.DefValue != "false" {
		t.Fatal("a model must not come back at sign-in by default")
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
		report["model"] != "Example-7B" || report["state"] != "ready" || report["starts_at_sign_in"] != false {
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

func TestLocalModelsHostKeepIsOptInAndReversible(t *testing.T) {
	f := newHostFixture(t)
	if _, err := runHostCommand(t, localModelsStartCmd, "a.gguf"); err != nil {
		t.Fatal(err)
	}
	if kept, err := localmodels.LoadKeptModel(f.dir); kept != nil || err != nil || f.autostart.Set {
		t.Fatalf("a plain start was kept: %+v, %v, %+v", kept, err, f.autostart)
	}
	localModelsKeep = true
	if _, err := runHostCommand(t, localModelsStartCmd, "a.gguf"); err != nil {
		t.Fatal(err)
	}
	kept, err := localmodels.LoadKeptModel(f.dir)
	if err != nil || kept == nil || filepath.Base(kept.Path) != "a.gguf" || !kept.AddedAutostart || !f.autostart.Set {
		t.Fatalf("kept = %+v, %v, %+v", kept, err, f.autostart)
	}

	// The installer's 'worker stop' stops the host but keeps the choice, and
	// the sign-in launcher brings the model back.
	if err := stopModelHostForReplace(t.Context(), f.dir, io.Discard); err != nil {
		t.Fatal(err)
	}
	if localmodels.HostPID(f.dir) != 0 {
		t.Fatal("the host still runs")
	}
	if only := startKeptModelHost(t.Context(), io.Discard); !only {
		t.Fatal("a PC with no registration has no worker to start")
	}
	f.waitState(t, localmodels.HostReady)
	f.enrolled = true
	if only := startKeptModelHost(t.Context(), io.Discard); only || f.spawns != 2 {
		t.Fatalf("enrolled launcher: only = %v, spawns = %d", only, f.spawns)
	}

	// An enrolled PC's worker uses the same entry, so stop leaves it.
	if _, err := runHostCommand(t, localModelsStopCmd); err != nil {
		t.Fatal(err)
	}
	if kept, _ := localmodels.LoadKeptModel(f.dir); kept != nil || !f.autostart.Set {
		t.Fatalf("after stop: kept = %+v, entry = %+v", kept, f.autostart)
	}
	if startKeptModelHost(t.Context(), io.Discard) || f.spawns != 2 {
		t.Fatal("a forgotten model came back")
	}
}

func TestLocalModelsHostForgetRemovesOnlyItsOwnSignInEntry(t *testing.T) {
	for _, existing := range []bool{false, true} {
		f := newHostFixture(t)
		if err := prepareModelHostDir(f.dir); err != nil {
			t.Fatal(err)
		}
		f.autostart = service.UserAutostartStatus{Set: existing, PointsAtThis: existing}
		path, _ := filepath.Abs("a.gguf")
		if err := keepModel(f.dir, localmodels.KeptModel{Path: path, Alias: "a"}); err != nil {
			t.Fatal(err)
		}
		if err := forgetKeptModel(f.dir); err != nil {
			t.Fatal(err)
		}
		if f.autostart.Set != existing {
			t.Errorf("entry existed = %v, after forget = %v", existing, f.autostart.Set)
		}
	}
}

func TestLocalModelsHostKeepFailureIsReported(t *testing.T) {
	f := newHostFixture(t)
	f.enableErr = errors.New("registry refused")
	localModelsKeep = true
	if _, err := runHostCommand(t, localModelsStartCmd, "a.gguf"); err == nil || !strings.Contains(err.Error(), "registry refused") {
		t.Fatalf("start --keep = %v", err)
	}
	if kept, _ := localmodels.LoadKeptModel(f.dir); kept != nil {
		t.Fatal("recorded a kept model with no sign-in entry")
	}
}

// The host's engine and endpoint both refuse a request without their own key,
// so an answer proves chat and the MCP tools found the host and sent it.
func TestLocalModelsHostServesChatAndMCPTools(t *testing.T) {
	f := newHostFixture(t)
	if host, err := findModelHost(); host != nil || err != nil {
		t.Fatalf("found a host before any start: %+v, %v", host, err)
	}
	if _, err := runHostCommand(t, localModelsStartCmd, "Example-7B.gguf"); err != nil {
		t.Fatal(err)
	}
	f.waitState(t, localmodels.HostReady)
	host, err := findModelHost()
	if err != nil || host == nil {
		t.Fatalf("findModelHost = %+v, %v", host, err)
	}
	// Both tools must bring an unloaded model back by themselves.
	unload := func() {
		t.Helper()
		if _, err := host.Unload(t.Context()); err != nil {
			t.Fatal(err)
		}
	}

	unload()
	client, err := newChatClient(localchat.EngineChoice{Engine: localmodels.HostEngineName, Model: host.Model, Port: host.Port})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.HealthCheck(t.Context()); err != nil {
		t.Fatal(err)
	}
	var answer strings.Builder
	if err := client.Stream(t.Context(), []localchat.Message{{Role: "user", Content: "hi"}}, 0, func(c localchat.StreamChunk) {
		answer.WriteString(c.Content)
	}); err != nil || answer.String() != "hello from the host" {
		t.Fatalf("chat = %q, %v", answer.String(), err)
	}
	client.APIKey = ""
	if err := client.HealthCheck(t.Context()); err == nil {
		t.Fatal("the host answered without its key")
	}

	deps := localMCPDeps{
		chatLister: func() []gateway.ChatUpstream { return nil },
		chatClient: mesh.NewClient((&net.Dialer{}).DialContext),
		modelHost:  findModelHost,
	}
	listed, err := localListModelsCall(t.Context(), deps)
	if err != nil || !strings.Contains(listed, `"engine":"local-model"`) || !strings.Contains(listed, `"Example-7B"`) ||
		strings.Contains(listed, host.Key) {
		t.Fatalf("local_list_models = %s, %v", listed, err)
	}
	unload()
	reply, err := localChatCall(t.Context(), deps, json.RawMessage(`{"prompt":"hi"}`))
	if err != nil || !strings.Contains(reply, "hello from the host") {
		t.Fatalf("local_chat = %s, %v", reply, err)
	}
}

// An open chat outlives its host. Whoever listens on the dead host's port next
// must receive neither the API key, which later hosts reuse, nor a message.
func TestLocalModelsHostChatRefusesAPortTakeover(t *testing.T) {
	f := newHostFixture(t)
	if _, err := runHostCommand(t, localModelsStartCmd, "Example-7B.gguf"); err != nil {
		t.Fatal(err)
	}
	host := f.waitState(t, localmodels.HostReady)
	client, err := newChatClient(localchat.EngineChoice{Engine: localmodels.HostEngineName, Model: host.Model, Port: host.Port})
	if err != nil {
		t.Fatal(err)
	}
	send := func(text string) error {
		return client.Stream(t.Context(), []localchat.Message{{Role: "user", Content: text}}, 0, func(localchat.StreamChunk) {})
	}
	if err := send("hi"); err != nil {
		t.Fatal(err)
	}
	if _, err := runHostCommand(t, localModelsStopCmd); err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(host.Port)))
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	other := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"state":"ready"}`)
	}))
	_ = other.Listener.Close()
	other.Listener = listener
	other.Start()
	defer other.Close()
	if err := send("private text"); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("send after the host stopped = %v", err)
	}
	if n := requests.Load(); n != 0 {
		t.Fatalf("the new listener received %d requests", n)
	}

	// The same chat works again once the user's own host is back, on whatever
	// port that host got.
	if _, err := runHostCommand(t, localModelsStartCmd, "Example-7B.gguf"); err != nil {
		t.Fatal(err)
	}
	f.waitState(t, localmodels.HostReady)
	if err := send("hi again"); err != nil || requests.Load() != 0 {
		t.Fatalf("send to the new host = %v, other listener saw %d requests", err, requests.Load())
	}
}

// A host that stops during the wait must not leave its old address in use.
func TestLocalModelsHostIsFoundAgainAfterTheWait(t *testing.T) {
	f := newHostFixture(t)
	if _, err := runHostCommand(t, localModelsStartCmd, "Example-7B.gguf"); err != nil {
		t.Fatal(err)
	}
	host := f.waitState(t, localmodels.HostReady)
	calls := 0
	find := func() (*localmodels.HostConnection, error) {
		if calls++; calls > 1 {
			return nil, nil
		}
		return host, nil
	}
	if got, err := readyModelHost(t.Context(), find, host.Model, nil); got != nil || err == nil {
		t.Fatalf("readyModelHost = %+v, %v", got, err)
	}
}

// The model host must never reach what the mesh gateway, the GPU queues or the
// heartbeat advertise.
func TestLocalModelsHostIsNotAdvertised(t *testing.T) {
	f := newHostFixture(t)
	if _, err := runHostCommand(t, localModelsStartCmd, "Example-7B.gguf"); err != nil {
		t.Fatal(err)
	}
	host := f.waitState(t, localmodels.HostReady)
	for _, engine := range status.DiscoverLocalEngines(t.Context()) {
		if engine.Port == host.Port {
			t.Fatalf("shared discovery reports the model host: %+v", engine)
		}
	}
}
