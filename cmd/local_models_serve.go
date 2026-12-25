package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/worklock"
	"github.com/aceteam-ai/citadel-cli/services"
	"github.com/spf13/cobra"
)

var localModelsIdleTimeout time.Duration

var localModelsServeCmd = &cobra.Command{
	Use:    "serve <gguf file>",
	Short:  "Run the per-user model host and its authenticated local endpoint",
	Hidden: true,
	Args:   cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		model, alias, server, err := resolveLocalModelServe(cmd, args[0])
		if err != nil {
			return err
		}
		stateDir := filepath.Join(localStateDir(), "models")
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
		defer stop()
		return serveLocalModelHost(ctx, stateDir, alias, localModelsIdleTimeout,
			func(ctx context.Context, progress func(int)) (*localmodels.RunningEngine, error) {
				// Every launch gets its own key. The engine has read the file
				// by the time it is ready.
				keyPath, err := createLocalEngineKey(stateDir)
				if err != nil {
					return nil, err
				}
				defer os.Remove(keyPath)
				key, err := os.ReadFile(keyPath)
				if err != nil {
					return nil, err
				}
				return localmodels.LaunchEngine(ctx, localmodels.EngineLaunchSpec{Server: server,
					Model: model, Alias: alias, KeyFile: keyPath,
					Key: strings.TrimSpace(string(key)), Progress: progress})
			}, cmd.OutOrStdout())
	},
}

// resolveLocalModelServe checks a model file and finds its served name and the
// verified engine that will run it. It is a variable so tests can run on an OS
// without the engine.
var resolveLocalModelServe = func(cmd *cobra.Command, file string) (model, alias, server string, err error) {
	if runtime.GOOS != "windows" || runtime.GOARCH != "amd64" {
		return "", "", "", fmt.Errorf("the managed engine currently requires Windows x64")
	}
	if model, err = filepath.Abs(file); err != nil {
		return "", "", "", err
	}
	info, err := os.Stat(model)
	if err != nil || !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(model), ".gguf") {
		return "", "", "", fmt.Errorf("model must be an existing GGUF file")
	}
	if alias, err = localModelAlias(model, localModelsAlias); err != nil {
		return "", "", "", err
	}
	server, err = installedLocalEngine(cmd)
	return model, alias, server, err
}

// serveLocalModelHost runs one model host for this OS user until ctx ends:
// owner lock, stable key, loopback endpoint, published state file.
func serveLocalModelHost(ctx context.Context, stateDir, alias string, idle time.Duration,
	launch localmodels.EngineLauncher, out io.Writer) error {
	if !filepath.IsAbs(stateDir) {
		return fmt.Errorf("local model state directory must be absolute")
	}
	if err := platform.EnsurePrivateDir(filepath.Dir(stateDir)); err != nil {
		return fmt.Errorf("secure local state directory: %w", err)
	}
	if err := platform.EnsurePrivateDir(stateDir); err != nil {
		return fmt.Errorf("secure local model state directory: %w", err)
	}
	lock, err := worklock.AcquireFile(filepath.Join(stateDir, localmodels.HostLockFileName), Version, nil)
	if err != nil {
		return fmt.Errorf("another model host is already running for this user: %w", err)
	}
	defer lock.Release()
	key, keyPath, err := localmodels.EnsureHostKey(stateDir)
	if err != nil {
		return err
	}
	control, err := localmodels.NewHostToken()
	if err != nil {
		return err
	}
	ctx, stopHost := context.WithCancel(ctx)
	defer stopHost()
	host, err := localmodels.NewHost(localmodels.HostConfig{
		Alias: alias, Key: key, Launch: launch, IdleTimeout: idle,
		ControlToken: control, Shutdown: stopHost,
		Logf: func(format string, args ...any) { fmt.Fprintf(out, format+"\n", args...) },
	})
	if err != nil {
		return err
	}
	// A fixed port keeps connected apps working across host restarts.
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(services.ModelHostPort)))
	if err != nil {
		listener, err = net.Listen("tcp4", "127.0.0.1:0")
	}
	if err != nil {
		return err
	}
	if err := host.SetListenAddr(listener.Addr()); err != nil {
		_ = listener.Close()
		return err
	}
	state := localmodels.HostState{Version: 1, PID: os.Getpid(),
		Port: listener.Addr().(*net.TCPAddr).Port, Model: alias, KeyFile: keyPath, ControlToken: control}
	statePath := filepath.Join(stateDir, localmodels.HostStateFileName)
	if err := localmodels.WriteHostState(stateDir, state); err != nil {
		_ = listener.Close()
		return err
	}
	defer os.Remove(statePath)
	server := &http.Server{Handler: host, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	hostDone := make(chan struct{})
	go func() { host.Run(runCtx); close(hostDone) }()
	host.Load()
	if _, err := fmt.Fprintf(out, "Local model endpoint: %s\nModel: %s\nAPI key file: %s\n",
		state.Endpoint(), alias, keyPath); err != nil {
		return err
	}
	var serveErr error
	select {
	case <-ctx.Done():
	case serveErr = <-served:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdown)
	stopRun()
	<-hostDone
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	return nil
}

func init() {
	localModelsServeCmd.Flags().StringVar(&localModelsVariant, "variant", "auto",
		"installed engine variant: auto, cuda-13.5, cuda-12.4, vulkan, or cpu")
	localModelsServeCmd.Flags().StringVar(&localModelsAlias, "alias", "",
		"model name to serve (default: derived from the file name)")
	localModelsServeCmd.Flags().DurationVar(&localModelsIdleTimeout, "idle-timeout",
		localmodels.DefaultHostIdleTimeout, "unload the model after this long without requests (negative: never)")
	localModelsCmd.AddCommand(localModelsServeCmd)
}
