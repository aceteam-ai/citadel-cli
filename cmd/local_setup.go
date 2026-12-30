// cmd/local_setup.go
//
// `citadel local setup` and the Windows double-click path (aceteam-ai/citadel-cli#1615,
// slice 1): the first-run setup page. internal/localviewer owns the server, its
// guard and every secret; this file owns what the page shows and does: the
// doctor results, the agent apps (cmd.harnesses) and the Connect action, which
// is mergeHarnessConfig, the same merge and backup as `local config --write`.
// The setup owner may check for a signed release once a day when enabled.
// Enrollment remains an explicit Connect action.
package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse"
	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/spf13/cobra"
)

// consoleProcessCount is the seam for Explorer launch detection.
var consoleProcessCount = platform.ConsoleProcessCount

// launchedFromExplorer reports whether this process is alone on its console,
// which is what a double-click in Explorer produces (a terminal always adds its
// shell to the console). `start citadel` and `Start-Process citadel` also get
// a console of their own and so also count; that is intended and documented. It is false on every other OS and when there is no
// console to ask.
func launchedFromExplorer() bool {
	n, err := consoleProcessCount()
	return err == nil && n == 1
}

// bareRunLocalSetupFn is the seam the double-click path runs through.
var bareRunLocalSetupFn = runLocalSetupCommand

// runRootCitadel is bare `citadel`. A double-click on Windows has no terminal to
// print to, so it opens the guided setup page instead of the bare dispatcher;
// every other launch is unchanged. The test is a console with no other process
// on it, so `start citadel` or any other new-console launch also opens setup,
// not only an Explorer double-click. It sits here, not in runBareCitadel, which
// is pinned to enrollment dispatch only.
func runRootCitadel(cmd *cobra.Command, args []string) {
	if launchedFromExplorer() {
		if err := bareRunLocalSetupFn(cmd.OutOrStdout()); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		}
		return
	}
	runBareCitadel(cmd, args)
}

// harnessInstalled reports whether the app's settings folder or file exists.
// An app that was never started may have neither; it then reads as not found.
func harnessInstalled(h harnessSpec, env harnessEnv) bool {
	p := h.path(env)
	if _, err := os.Stat(p); err == nil {
		return true
	}
	dir := filepath.Dir(p)
	if h.name == "claude-code" {
		// The file sits in the home folder, which always exists; Claude Code's
		// own settings folder is the sign it has run.
		dir = filepath.Join(filepath.Dir(p), ".claude")
		if env.claudeDir != "" {
			dir = env.claudeDir
		}
	}
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

func setupApps(env harnessEnv) []localviewer.SetupApp {
	status := map[string]harnessConfigStatus{}
	for _, st := range detectHarnessConfigs(env) {
		status[st.Harness] = st
	}
	var out []localviewer.SetupApp
	for _, h := range harnesses {
		app := localviewer.SetupApp{Name: h.name, Title: h.title, Path: h.path(env), Note: h.unverified(env)}
		switch {
		case status[h.name].Points:
			app.State = "connected"
		case harnessInstalled(h, env):
			app.State = "available"
		default:
			app.State = "not_found"
		}
		out = append(out, app)
	}
	return out
}

func harnessNextStep(h harnessSpec) string {
	return fmt.Sprintf("Next: restart %s, then ask it to browse a site.", h.title)
}

// setupConnect is the Connect click. expectedPath is the file the page showed;
// a mismatch means the page is stale, so nothing is written.
// replace is the human's second confirmation to overwrite a different citadel
// entry in that file.
func setupConnect(name, expectedPath, exe string, replace bool, env harnessEnv, now time.Time) (localviewer.SetupConnectResult, error) {
	h, ok := findHarness(name)
	if !ok {
		return localviewer.SetupConnectResult{}, fmt.Errorf("unknown app %q", name)
	}
	path := h.path(env)
	if path != expectedPath {
		return localviewer.SetupConnectResult{}, errors.New("the settings file changed since this page loaded; reload the page and try again")
	}
	if !harnessInstalled(h, env) {
		return localviewer.SetupConnectResult{}, fmt.Errorf("%s was not found on this computer", h.title)
	}
	_, statErr := os.Stat(path)
	existed := statErr == nil
	// The Connect click consents to adding Citadel. Replacing a different
	// existing citadel entry is not covered by it, so that is declined unless the
	// page's second dialog confirmed it.
	written, err := mergeHarnessConfig(h, path, exe, func(string) bool { return replace }, replace, now)
	res := localviewer.SetupConnectResult{Path: path}
	var differs entryDiffersError
	switch {
	case errors.Is(err, errAlreadyConfigured):
		res.Outcome = "already"
		res.Message = fmt.Sprintf("%s already has Citadel; nothing changed.", h.title)
	case errors.Is(err, errWriteDeclined), errors.As(err, &differs):
		res.Outcome = "declined"
		res.Message = fmt.Sprintf("%s already has a different \"citadel\" entry, so nothing was changed. To replace it, run: %s local config %s --write", h.title, quoteExe(exe), h.name)
		return res, nil
	case err != nil && replace:
		log.Printf("[setup] replace the entry of %s: %v", h.name, err)
		return localviewer.SetupConnectResult{}, fmt.Errorf("Citadel couldn't replace the entry, so nothing was changed. Edit %s's settings file by hand.", h.title)
	case err != nil:
		return localviewer.SetupConnectResult{}, err
	default:
		res.Outcome = "written"
		res.Path = written
		res.Backup = existed
		res.Message = fmt.Sprintf("Added Citadel to %s.", written)
		if existed {
			res.Message += " The previous file was saved beside it with a .bak name."
		}
	}
	res.NextStep = harnessNextStep(h)
	return res, nil
}

// genericEntry is the copyable MCP entry for apps Citadel has no writer for.
func genericEntry(exe string) string {
	return renderBlock(harnessSpec{
		entry: func(exe string) map[string]any { return map[string]any{"command": exe, "args": localArgs} },
	}, exe)
}

type localSetupDeps struct {
	stateDir func() string
	env      func() harnessEnv
	doctor   func(full bool) []localviewer.SetupCheck
	exe      string
	openURL  func(string) error
	now      func() time.Time
	// enroll and enrollOptions run "Connect this PC to AceTeam"; nil enroll
	// hides it. enrollOptions is called at click time.
	enroll        func(ctx context.Context, opts enrollOptions) (*enrollResult, error)
	enrollOptions func() enrollOptions
	// enrollAlready names this PC's existing registration.
	enrollAlready func(configDir string) (nodeName, orgName string)
	// enrollCheck refuses a node config dir outside this user's own folder
	// (productionSetupNodeDirCheck); it runs before each start.
	enrollCheck func(configDir string) error
	// posture writes the co-browse-only permissions after a successful
	// enrollment from this page (writeSetupPosture).
	posture func(configDir string) error
	// quarantine stops the worker and removes autostart after a failed
	// posture save (setupPostureQuarantine).
	quarantine func()
	// nodePerms builds the Files and Shell toggles; busy refuses a change
	// while an enrollment or action runs. Nil hides them.
	nodePerms func(busy func() bool) *localviewer.NodePermissionHooks
	// disconnect is Disconnect this PC (nil hides it); worker builds the
	// worker start's deps (nil hides it).
	disconnect func() localviewer.SetupActionResult
	worker     func(offered func() bool) setupWorkerDeps
	updates    *setupUpdateDeps
	// connection and workerState are the page's live, read-only facts about
	// this PC's registration and background worker.
	connection  func() localviewer.SetupConnection
	workerState func() *localviewer.SetupWorker
	// reveal is Show in folder; nil hides it.
	reveal      *setupRevealDeps
	appHosted   bool
	focusApp    func() error
	updateCheck func(context.Context)
}

// errDesktopAppUnavailable means no bundled desktop app binary is known (a
// non-Windows host), or it is missing beside the CLI. The setup server still
// owns the token file, but this process cannot hand off to it, so serveLocalSetup
// falls back to this process's own browser page.
var errDesktopAppUnavailable = errors.New("Citadel desktop app is unavailable beside the CLI")

func focusInstalledDesktopApp(exe string) error {
	if runtime.GOOS != "windows" {
		return errDesktopAppUnavailable
	}
	path := filepath.Join(filepath.Dir(exe), "citadel-desktop.exe")
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return errDesktopAppUnavailable
	}
	child := exec.Command(path)
	child.Stdout = io.Discard
	child.Stderr = io.Discard
	if err := child.Start(); err != nil {
		return fmt.Errorf("focus Citadel desktop app: %w", err)
	}
	return child.Process.Release()
}

func realLocalSetupDeps() (localSetupDeps, error) {
	exe, err := citadelExecutable()
	if err != nil {
		return localSetupDeps{}, fmt.Errorf("find the citadel executable: %w", err)
	}
	return localSetupDeps{
		stateDir:    localStateDir,
		env:         systemHarnessEnv,
		exe:         exe,
		openURL:     platform.OpenURL,
		focusApp:    func() error { return focusInstalledDesktopApp(exe) },
		now:         time.Now,
		updates:     productionSetupUpdateDeps(),
		updateCheck: runLocalUpdateChecks,
		// The node config dir (where the grant is saved) is resolved per
		// click by productionEnrollOptions; the page's own token stays in
		// stateDir's private SetupDirName.
		enroll:        productionEnroll,
		enrollOptions: productionEnrollOptions,
		enrollAlready: setupAlreadyInfo,
		enrollCheck:   productionSetupNodeDirCheck,
		quarantine:    setupPostureQuarantine,
		posture: func(dir string) error {
			return writeSetupPosture(dir, platform.ConfigDir())
		},
		reveal: &setupRevealDeps{
			env: systemHarnessEnv, logDir: setupLogDir(runtime.GOOS),
			workspace: workspaceDirPathAbs, show: platform.RevealPath,
		},
		connection:  productionSetupConnection,
		workerState: func() *localviewer.SetupWorker { return productionSetupWorkerState(runtime.GOOS, exe) },
		nodePerms: func(busy func() bool) *localviewer.NodePermissionHooks {
			return newNodePermissionHooks(productionNodePermissionDeps("setup_page", busy))
		},
		disconnect: func() localviewer.SetupActionResult { return disconnectThisPC(productionDisconnectDeps()) },
		worker: func(offered func() bool) setupWorkerDeps {
			return productionSetupWorkerDeps(runtime.GOOS, exe, offered)
		},
		doctor: func(full bool) []localviewer.SetupCheck {
			d := realLocalDoctorDeps(!full)
			d.server = localSetupServer
			d.setupPage = true
			checks, _ := collectLocalDoctor(d)
			out := make([]localviewer.SetupCheck, len(checks))
			for i, c := range checks {
				out[i] = setupCheck(c)
			}
			return out
		},
	}, nil
}

// newCachedSetupDoctor runs the doctor once now (setup start) and again only
// when the full check is requested. The page polls /api/setup/state every few
// seconds; serving the cached result keeps those polls from probing the
// co-browse owner lock (which would refuse an agent's first start with the
// setup PID) or re-verifying the audit chain.
func newCachedSetupDoctor(run func(full bool) []localviewer.SetupCheck) func(full bool) []localviewer.SetupCheck {
	var mu sync.Mutex
	cached := run(false)
	return func(full bool) []localviewer.SetupCheck {
		mu.Lock()
		defer mu.Unlock()
		if full {
			cached = run(true)
		}
		return cached
	}
}

// newLocalSetupServer builds the setup page's server. It uses its own private
// dir so it never replaces a running co-browse owner's token file. The
// enroller is nil when d has no enroll function.
func newLocalSetupServer(d localSetupDeps) (*localviewer.Server, *setupEnroller) {
	dir := d.stateDir()
	var enroller *setupEnroller
	setup := &localviewer.SetupConfig{
		Doctor: newCachedSetupDoctor(func(full bool) []localviewer.SetupCheck {
			checks := d.doctor(full)
			if d.enroll != nil {
				checks = setupPageChecks(checks)
			}
			return checks
		}),
		Apps:        func() []localviewer.SetupApp { return setupApps(d.env()) },
		MaxSessions: localcobrowse.DefaultMaxSessions,
		Connect: func(name, path string, replace bool) (localviewer.SetupConnectResult, error) {
			if replace && enroller != nil {
				if err := enroller.beginAction(); err != nil {
					return localviewer.SetupConnectResult{}, err
				}
				defer enroller.endAction()
			}
			return setupConnect(name, path, d.exe, replace, d.env(), d.now())
		},
		Sessions: func() ([]localviewer.SetupSession, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			s, _, err := localviewer.RequestSummary(ctx, dir, nil)
			return s, err
		},
		OpenViewer: func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, file, err := localviewer.RequestLaunch(ctx, dir, nil)
			if err != nil {
				return err
			}
			if file == "" {
				return errors.New("the viewer could not write its one-time launch file")
			}
			return d.openURL(file)
		},
		GenericEntry: genericEntry(d.exe),
		Version:      Version,
		Connection:   d.connection,
		Worker:       d.workerState,
	}
	if d.enroll != nil && d.enrollOptions != nil {
		enroller = newSetupEnroller(d.enrollOptions, d.enroll, d.openURL, d.enrollAlready)
		enroller.check = d.enrollCheck
		enroller.posture = d.posture
		enroller.quarantine = d.quarantine
		enroller.hooks(setup)
	}
	// exclusive runs a Disconnect or worker start alone: never during an
	// enrollment, and no enrollment starts while it runs.
	exclusive := func(run func() (localviewer.SetupActionResult, error)) func() (localviewer.SetupActionResult, error) {
		return func() (localviewer.SetupActionResult, error) {
			if enroller != nil {
				if err := enroller.beginAction(); err != nil {
					return localviewer.SetupActionResult{}, err
				}
				defer enroller.endAction()
			}
			return run()
		}
	}
	if d.disconnect != nil {
		setup.Disconnect = exclusive(func() (localviewer.SetupActionResult, error) {
			res := d.disconnect()
			if enroller != nil && disconnectLoggedOut(res) {
				enroller.resetAfterDisconnect()
			}
			return res, nil
		})
	}
	if enroller != nil && d.posture != nil {
		setup.RetryPosture = exclusive(enroller.retryPosture)
	}
	if d.worker != nil && enroller != nil {
		setup.StartWorker = exclusive(func() (localviewer.SetupActionResult, error) {
			deps := d.worker(enroller.workerOffered)
			if d.updates != nil {
				deps.keepUpdated = d.updates.start
			}
			return startSetupWorker(deps)
		})
	}
	if d.worker != nil {
		// Pause and Resume need no offer from this page session; resume's own
		// checks decide (local_setup_worker_control.go).
		noOffer := func() bool { return false }
		setup.PauseWorker = exclusive(func() (localviewer.SetupActionResult, error) {
			return pauseSetupWorker(d.worker(noOffer))
		})
		setup.ResumeWorker = exclusive(func() (localviewer.SetupActionResult, error) {
			return resumeSetupWorker(d.worker(noOffer))
		})
	}
	if d.updates != nil {
		setup.UpdateState = d.updates.view
		setup.DisableAutoUpdate = exclusive(d.updates.turnOff)
		setup.EnableAutoUpdate = exclusive(d.updates.turnOn)
		if d.updates.workerState != nil {
			setup.WorkerUpdateState = d.updates.workerView
			setup.DisableWorkerAutoUpdate = exclusive(d.updates.turnWorkerOff)
			setup.EnableWorkerAutoUpdate = exclusive(d.updates.turnWorkerOn)
		}
	}
	if d.reveal != nil {
		setup.Reveal = func(target string) error {
			_, err := exclusive(func() (localviewer.SetupActionResult, error) {
				return localviewer.SetupActionResult{}, revealForSetup(*d.reveal, target)
			})()
			return err
		}
	}
	var nodePerms *localviewer.NodePermissionHooks
	if d.nodePerms != nil {
		var busy func() bool
		if enroller != nil {
			busy = enroller.Busy
		}
		nodePerms = d.nodePerms(busy)
	}
	return localviewer.New(localviewer.Config{
		TokenDir:        dir,
		PrivateDir:      localviewer.SetupDirName,
		OpenURL:         d.openURL,
		Now:             d.now,
		MaxSessions:     localcobrowse.DefaultMaxSessions,
		Setup:           setup,
		AppHosted:       d.appHosted,
		NodePermissions: nodePerms,
	}), enroller
}

// runLocalSetup serves the setup page, opens it, and blocks until ctx ends
// (a signal, or the console window closing). A running enrollment is then
// canceled and given a bounded wait to roll back before the page closes.
func runLocalSetup(ctx context.Context, d localSetupDeps, out io.Writer) error {
	return serveLocalSetup(ctx, d, out, nil)
}

func runAppHostedLocalSetup(ctx context.Context, d localSetupDeps, out io.Writer, in io.Reader) error {
	d.appHosted = true
	return serveLocalSetup(ctx, d, out, in)
}

func serveLocalSetup(ctx context.Context, d localSetupDeps, out io.Writer, in io.Reader) error {
	if !d.appHosted && d.focusApp != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		active := localviewer.AppHostedSetupActive(probeCtx, d.stateDir(), nil)
		cancel()
		if active {
			if err := d.focusApp(); !errors.Is(err, errDesktopAppUnavailable) {
				return err
			}
			// No desktop app binary owns this server, for example a second
			// start on a host without the bundled app: serve the browser page
			// here, without touching the app-hosted server's token file.
		}
	}
	srv, enroller := newLocalSetupServer(d)
	if err := srv.Start(); err != nil {
		return err
	}
	defer srv.Close()
	if d.updateCheck != nil {
		checkCtx, stopChecks := context.WithCancel(ctx)
		defer stopChecks()
		go d.updateCheck(checkCtx)
	}
	if enroller != nil {
		defer enroller.Shutdown(setupEnrollShutdownWait)
	}
	if d.appHosted {
		handshake := struct {
			URL     string `json:"url"`
			Version string `json:"version"`
			PID     int    `json:"pid"`
		}{URL: srv.MintURL(), Version: Version, PID: os.Getpid()}
		if err := json.NewEncoder(out).Encode(handshake); err != nil {
			return fmt.Errorf("write setup app handshake: %w", err)
		}
		if enroller != nil {
			reportCtx, stopReport := context.WithCancel(ctx)
			defer stopReport()
			// Not waited for: a stalled app must not delay the shutdown below.
			go reportSetupProgress(reportCtx, out, enroller.State, setupProgressPoll)
		}
		stdinDone := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, in)
			close(stdinDone)
		}()
		select {
		case <-ctx.Done():
		case <-stdinDone:
		}
		return nil
	}
	// A browser's first-run UI can cover the setup tab. Keep this conditional
	// guidance in the console, before opening the browser; do not inspect or
	// change browser profiles to determine whether welcome screens will appear.
	if d.env().goos == "windows" {
		fmt.Fprintln(out, "If Microsoft Edge shows welcome screens, finish them, then return to the Citadel setup tab. Keep this window open.")
	}
	if err := srv.Open(); err != nil {
		link := srv.MintURL()
		fmt.Fprintln(out, "Could not open a browser. Open this link (it works once, for two minutes):")
		fmt.Fprintln(out, link)
	}
	fmt.Fprintln(out, "Setup is open in your browser. Close this window to stop.")
	<-ctx.Done()
	return nil
}

// setupProgressPoll is how often an app-hosted setup looks for a new stage.
const setupProgressPoll = time.Second

// setupProgress is one line on the app-hosted stdout pipe after the handshake.
type setupProgress struct {
	EnrollStage  string `json:"enroll_stage"`
	PostureRetry bool   `json:"posture_retry"`
}

// reportSetupProgress tells the desktop app, over their private pipe, when the
// page's enrollment stage changes, so the tray can show it. No code, link or
// name is sent. It returns when ctx ends or the app stops reading.
func reportSetupProgress(ctx context.Context, out io.Writer, state func() localviewer.SetupEnrollState, poll time.Duration) {
	last := setupProgress{EnrollStage: setupEnrollIdle}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		st := state()
		if now := (setupProgress{EnrollStage: st.Stage, PostureRetry: st.PostureRetry}); now != last && st.Stage != "" {
			if err := json.NewEncoder(out).Encode(now); err != nil {
				return
			}
			last = now
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

var localSetupCmd = &cobra.Command{
	Use:   "setup",
	Short: "Open the guided setup page in your browser",
	Long: `Opens a setup page in your default browser: a plain-language check of this
computer, a Connect button for each agent app Citadel finds, and your live
browser sessions. It runs on 127.0.0.1 only, behind a one-time link. It also
has an optional button to connect this PC to AceTeam; it connects to AceTeam
only when you click that button. On Windows it also opens when you double-click
citadel.exe. Close this window to stop it.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runLocalSetupCommand(cmd.OutOrStdout())
	},
}

var localSetupAppHosted bool
var localSetupDepsFn = realLocalSetupDeps
var localSetupInput io.Reader = os.Stdin

func runLocalSetupCommand(out io.Writer) error {
	d, err := localSetupDepsFn()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if localSetupAppHosted {
		return runAppHostedLocalSetup(ctx, d, out, localSetupInput)
	}
	return runLocalSetup(ctx, d, out)
}

func init() {
	localSetupCmd.Flags().BoolVar(&localSetupAppHosted, "app-hosted", false, "Serve setup for the desktop app")
	_ = localSetupCmd.Flags().MarkHidden("app-hosted")
	localCmd.AddCommand(localSetupCmd)
}
