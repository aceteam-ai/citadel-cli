package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localmodels"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/service"
	"github.com/spf13/cobra"
)

// The per-user model host (#2153): `local models start` spawns the hidden
// `local models serve`, which supervises the engine and serves the endpoint
// until `local models stop`. `--keep` brings it back at sign-in through the
// per-user worker launcher (startKeptModelHost).

var (
	localModelsKeep       bool
	localModelsStatusJSON bool
)

// modelHostStartWait bounds how long start waits for the host to report in.
const modelHostStartWait = 15 * time.Second

func modelHostDir() string { return filepath.Join(localStateDir(), "models") }

func modelHostLogPath(dir string) string { return filepath.Join(dir, "model-host.log") }

func prepareModelHostDir(dir string) error {
	for _, path := range []string{filepath.Dir(dir), dir} {
		if err := platform.EnsurePrivateDir(path); err != nil {
			return fmt.Errorf("secure the local model state directory: %w", err)
		}
	}
	return nil
}

// spawnModelHost starts the host hidden and detached (a test seam).
var spawnModelHost = func(dir string, kept localmodels.KeptModel) error {
	exe, err := citadelExecutable()
	if err != nil {
		return fmt.Errorf("resolve the citadel executable: %w", err)
	}
	logFile, err := openBackgroundLog(modelHostLogPath(dir))
	if err != nil {
		return err
	}
	defer logFile.Close()
	_, err = startDetachedSupervisor(exe, []string{"local", "models", "serve",
		"--alias=" + kept.Alias, "--variant=" + kept.Variant, "--idle-timeout=" + kept.IdleTimeout, "--", kept.Path}, logFile)
	return err
}

var localModelsStartCmd = &cobra.Command{
	Use:   "start <gguf file>",
	Short: "Run a downloaded model in the background",
	Long: `Loads a downloaded GGUF model and keeps it available in the background, on an
OpenAI-compatible endpoint that only this computer can reach and that needs an
API key. No AceTeam account is needed.

An unused model leaves memory after --idle-timeout and loads again on the next
request. It does not come back after you sign out or restart, unless you use
--keep.`,
	Args:         cobra.ExactArgs(1),
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		model, alias, _, err := resolveLocalModelServe(cmd, args[0])
		if err != nil {
			return err
		}
		dir := modelHostDir()
		if err := prepareModelHostDir(dir); err != nil {
			return err
		}
		choice := localmodels.KeptModel{Path: model, Alias: alias, Variant: localModelsVariant, IdleTimeout: localModelsIdleTimeout.String()}
		connection, err := startModelHost(cmd.Context(), dir, choice)
		if err != nil {
			return err
		}
		if localModelsKeep {
			err = keepModel(dir, choice)
		} else {
			err = forgetKeptModel(dir)
		}
		if err != nil {
			return fmt.Errorf("the model is starting, but its sign-in setting was not saved: %w", err)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(),
			"Loading %s in the background.\nEndpoint: %s/v1\nAPI key file: %s\nSee progress with 'citadel local models status' and stop it with 'citadel local models stop'.\n",
			connection.Model, connection.BaseURL(), connection.KeyFile)
		return err
	},
}

// startModelHost makes the chosen model the hosted one. The same model already
// running is success; a failed one is replaced; another model is refused, so a
// start never throws away a model that is in use.
func startModelHost(ctx context.Context, dir string, choice localmodels.KeptModel) (*localmodels.HostConnection, error) {
	running, err := localmodels.FindHost(dir)
	if err != nil {
		return nil, err
	}
	if running != nil {
		st, err := running.Status(ctx)
		if err != nil {
			return nil, err
		}
		if st.State != localmodels.HostFailed {
			if running.Model != choice.Alias {
				return nil, fmt.Errorf("%s is already running; stop it first with 'citadel local models stop'", running.Model)
			}
			_, err := running.Load(ctx)
			return running, err
		}
		if err := shutdownModelHost(ctx, dir, running); err != nil {
			return nil, err
		}
	}
	if err := spawnModelHost(dir, choice); err != nil {
		return nil, fmt.Errorf("start the model host: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, modelHostStartWait)
	defer cancel()
	for {
		if connection, err := localmodels.FindHost(dir); err != nil || connection != nil {
			return connection, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the model host did not start; see %s", modelHostLogPath(dir))
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// shutdownModelHost stops the host and waits until it is gone.
func shutdownModelHost(ctx context.Context, dir string, connection *localmodels.HostConnection) error {
	if _, err := connection.Shutdown(ctx); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, modelHostStartWait)
	defer cancel()
	for {
		if localmodels.HostPID(dir) != connection.PID {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("the model host did not stop")
		case <-time.After(50 * time.Millisecond):
		}
	}
}

var localModelsStopCmd = &cobra.Command{
	Use:          "stop",
	Short:        "Stop the running local model and forget --keep",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		dir := modelHostDir()
		connection, err := localmodels.FindHost(dir)
		if err != nil {
			return err
		}
		if connection != nil {
			if err := shutdownModelHost(cmd.Context(), dir, connection); err != nil {
				return err
			}
		}
		if err := forgetKeptModel(dir); err != nil {
			return err
		}
		message := "No local model is running."
		if connection != nil {
			message = "Stopped " + connection.Model + "."
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), message)
		return err
	},
}

// stopModelHostForReplace stops a running host but keeps the user's --keep
// choice. The Windows installer calls 'citadel worker stop' before it replaces
// or removes the binary, which a running host would hold open.
func stopModelHostForReplace(ctx context.Context, dir string, out io.Writer) error {
	connection, err := localmodels.FindHost(dir)
	if err != nil || connection == nil {
		return err
	}
	if err := shutdownModelHost(ctx, dir, connection); err != nil {
		return fmt.Errorf("stop the local model host: %w", err)
	}
	_, err = fmt.Fprintf(out, "Stopped the local model %s.\n", connection.Model)
	return err
}

var localModelsUnloadCmd = &cobra.Command{
	Use:          "unload",
	Short:        "Free the local model's memory until the next request",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		connection, err := localmodels.FindHost(modelHostDir())
		if err != nil {
			return err
		}
		if connection == nil {
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "No local model is running.")
			return err
		}
		if _, err := connection.Unload(cmd.Context()); err != nil {
			return err
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Unloaded %s. The next request loads it again.\n", connection.Model)
		return err
	},
}

// modelHostReport is `local models status --json`. It holds no credential.
type modelHostReport struct {
	Running bool `json:"running"`
	*localmodels.HostStatus
	Endpoint     string `json:"endpoint,omitempty"`
	KeyFile      string `json:"key_file,omitempty"`
	StartsAtSign bool   `json:"starts_at_sign_in"`
}

var localModelsStatusCmd = &cobra.Command{
	Use:          "status",
	Short:        "Show the running local model",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		dir := modelHostDir()
		connection, err := localmodels.FindHost(dir)
		if err != nil {
			return err
		}
		var report modelHostReport
		if kept, err := localmodels.LoadKeptModel(dir); err != nil {
			return err
		} else if kept != nil {
			exe, _ := citadelExecutable()
			entry, err := userAutostartStatus(exe)
			report.StartsAtSign = err == nil && entry.Set && entry.PointsAtThis && !entry.DisabledByUser
		}
		if connection != nil {
			st, err := connection.Status(cmd.Context())
			if err != nil {
				return err
			}
			report.Running, report.HostStatus = true, &st
			report.Endpoint, report.KeyFile = connection.BaseURL()+"/v1", connection.KeyFile
		}
		out := cmd.OutOrStdout()
		if localModelsStatusJSON {
			encoder := json.NewEncoder(out)
			encoder.SetIndent("", "  ")
			return encoder.Encode(report)
		}
		return printModelHostReport(out, report)
	},
}

func printModelHostReport(out io.Writer, report modelHostReport) error {
	if !report.Running {
		_, err := fmt.Fprintln(out, "No local model is running.")
		return err
	}
	state := string(report.State)
	switch {
	case report.State == localmodels.HostFailed:
		state += ". " + localmodels.HostFailureText(report.Reason)
	case report.State == localmodels.HostLoading && report.ProgressPercent > 0:
		state += fmt.Sprintf(" (%d%%)", report.ProgressPercent)
	case report.State == localmodels.HostUnloaded:
		state += ". The next request loads it"
	}
	atSignIn := "no"
	if report.StartsAtSign {
		atSignIn = "yes"
	}
	_, err := fmt.Fprintf(out, "Model: %s\nState: %s\nEndpoint: %s\nAPI key file: %s\nStarts at sign-in: %s\n",
		report.Model, state, report.Endpoint, report.KeyFile, atSignIn)
	return err
}

// Seams over the one per-user sign-in entry and this PC's enrollment.
var (
	userAutostartStatus = service.UserAutostart
	enableModelSignIn   = func(exe string) error {
		return enableUserAutostart(exe, autostartExeOwnership, service.EnableUserAutostart)
	}
	disableModelSignIn = service.DisableUserAutostart
	pcIsEnrolled       = network.HasState
)

// keepModel records the model and makes sure the sign-in entry that starts the
// per-user launcher exists. There is one entry for the worker and the model
// host, so uninstall and disconnect already know how to remove it.
func keepModel(dir string, choice localmodels.KeptModel) error {
	previous, err := localmodels.LoadKeptModel(dir)
	if err != nil {
		return err
	}
	choice.AddedAutostart = previous != nil && previous.AddedAutostart
	exe, err := citadelExecutable()
	if err != nil {
		return err
	}
	entry, err := userAutostartStatus(exe)
	if err != nil {
		return err
	}
	if !entry.Set || !entry.PointsAtThis {
		if err := enableModelSignIn(exe); err != nil {
			return err
		}
		choice.AddedAutostart = choice.AddedAutostart || !entry.Set
	}
	return localmodels.SaveKeptModel(dir, choice)
}

// forgetKeptModel undoes keepModel. The sign-in entry goes only when keeping a
// model created it and this PC has no worker that uses it by now.
func forgetKeptModel(dir string) error {
	kept, err := localmodels.LoadKeptModel(dir)
	if err != nil {
		return err
	}
	if kept != nil && kept.AddedAutostart && !pcIsEnrolled() {
		if err := disableModelSignIn(); err != nil {
			return err
		}
	}
	return localmodels.ForgetKeptModel(dir)
}

// startKeptModelHost is the sign-in half of --keep, run by the per-user worker
// launcher. It reports whether that is all the launcher has to do: a PC with a
// kept model and no AceTeam registration has no worker to run.
func startKeptModelHost(ctx context.Context, out io.Writer) (only bool) {
	dir := modelHostDir()
	kept, err := localmodels.LoadKeptModel(dir)
	if err != nil {
		fmt.Fprintf(out, "Warning: %v\n", err)
		return false
	}
	if kept == nil {
		return false
	}
	if _, err := startModelHost(ctx, dir, *kept); err != nil {
		fmt.Fprintf(out, "Warning: the kept local model did not start: %v\n", err)
	}
	return !pcIsEnrolled()
}

func init() {
	localModelsStartCmd.Flags().StringVar(&localModelsVariant, "variant", "auto",
		"installed engine variant: auto, cuda-13.5, cuda-12.4, vulkan, or cpu")
	localModelsStartCmd.Flags().StringVar(&localModelsAlias, "alias", "",
		"model name to serve (default: derived from the file name)")
	localModelsStartCmd.Flags().DurationVar(&localModelsIdleTimeout, "idle-timeout", localmodels.DefaultHostIdleTimeout,
		"free the model's memory after this long without requests (negative: never)")
	localModelsStartCmd.Flags().BoolVar(&localModelsKeep, "keep", false, "start this model again when you sign in")
	localModelsStatusCmd.Flags().BoolVar(&localModelsStatusJSON, "json", false, "print the status as JSON")
	localModelsCmd.AddCommand(localModelsStartCmd, localModelsStopCmd,
		localModelsUnloadCmd, localModelsStatusCmd)
}
