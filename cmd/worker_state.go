// cmd/worker_state.go
//
// `citadel worker state`: the per-user background worker as one JSON object
// (citadel-cli#2136), which the desktop app's tray polls. It is read-only and
// makes no outbound call: it reads the same facts as the setup page, plus the
// running worker's connection over the owner-only local session control
// endpoint. PersistentPreRun skips startup work for it (isWorkerStateCommand).
//
// It also holds the rule that the per-user worker never starts beside an
// administrator-installed Windows service (checkNoMachineService).
package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nodesession"
	"github.com/aceteam-ai/citadel-cli/internal/service"
	"github.com/aceteam-ai/citadel-cli/internal/update"
	"github.com/spf13/cobra"
)

// errMachineServiceRuns refuses the per-user worker on a PC where an
// administrator's Citadel service already runs one.
var errMachineServiceRuns = errors.New("an administrator installed the Citadel service on this PC and it is running, so the background worker for this user was not started; ask an administrator to manage it")

// machineServiceActive is a test seam over the service manager query.
var machineServiceActive = service.MachineServiceActive

// checkNoMachineService fails when the administrator's service is active, and
// also when that cannot be determined.
func checkNoMachineService() error {
	active, err := machineServiceActive()
	if err != nil {
		return fmt.Errorf("could not check for an administrator-installed Citadel service: %w", err)
	}
	if active {
		return errMachineServiceRuns
	}
	return nil
}

// workerStateReport is the command's output. Fields may be added; the desktop
// app ignores ones it does not know.
type workerStateReport struct {
	Version  string `json:"version"`
	Enrolled bool   `json:"enrolled"`
	// MachineService: an administrator's Citadel service is active here, so
	// the per-user worker is not offered.
	MachineService bool `json:"machine_service"`
	// Worker is null when this user has no per-user worker to report (Linux, a
	// node folder outside the user's profile, unreadable launchd).
	Worker *workerStateWorker `json:"worker"`
	// CanResume: starting the stopped worker is allowed now.
	CanResume bool `json:"can_resume"`
	// UpdateAvailable is a newer release already known to this PC, set only
	// while automatic updates are on. Nothing is fetched.
	UpdateAvailable string `json:"update_available,omitempty"`
	LogDir          string `json:"log_dir,omitempty"`
}

type workerStateWorker struct {
	// Running is the supervisor's liveness (on macOS, launchd's job).
	Running       bool   `json:"running"`
	SupervisorPID int    `json:"supervisor_pid,omitempty"`
	Autostart     string `json:"autostart"`
	// Connected is null when the worker is stopped or did not answer.
	Connected *bool `json:"connected"`
}

type workerStateDeps struct {
	goos         string
	enrolled     func() bool
	postureHolds func() bool
	nodeDir      func() (string, error)
	read         func(nodeDir string) userWorkerState
	// session asks the running worker for its status over local control.
	session sessionStatusRequester
	updates func() (*update.State, error)
}

func productionWorkerStateDeps(exe string) workerStateDeps {
	return workerStateDeps{
		goos:         runtime.GOOS,
		enrolled:     hasNodeRegistration,
		postureHolds: func() bool { return setupPostureHolds(nodeConfigDirFn()) },
		nodeDir:      userWorkerNodeDir,
		read:         func(nodeDir string) userWorkerState { return readUserWorkerState(exe, nodeDir) },
		session:      network.SessionControlStatusRequest,
		updates:      update.LoadState,
	}
}

func collectWorkerState(ctx context.Context, d workerStateDeps) workerStateReport {
	r := workerStateReport{Version: Version, Enrolled: d.enrolled()}
	serviceErr := checkNoMachineService()
	r.MachineService = errors.Is(serviceErr, errMachineServiceRuns)
	if st, err := d.updates(); err == nil && st.AutoUpdate && st.AvailableUpdate != "" {
		if newer, err := update.IsNewerVersion(Version, st.AvailableUpdate); err == nil && newer {
			r.UpdateAvailable = st.AvailableUpdate
		}
	}
	if d.goos != "windows" && d.goos != "darwin" {
		return r
	}
	dir, err := d.nodeDir()
	if err != nil {
		return r
	}
	uw := d.read(dir)
	view := setupWorkerView(d.goos, uw)
	if view == nil {
		return r
	}
	if d.goos == "windows" {
		r.LogDir = filepath.Dir(backgroundLogPath(dir))
	}
	r.Worker = &workerStateWorker{Running: view.Running, SupervisorPID: uw.SupervisorPID, Autostart: view.Autostart}
	if view.Running {
		if st, err := loadSessionViewStatus(ctx, network.GetStateDir(), d.session); err == nil && st.Mode == string(nodesession.Worker) {
			r.Worker.Connected = &st.Connected
		}
		return r
	}
	// The setup page's rule: only a registered PC whose co-browse-only posture
	// still holds. A failed posture save stops the worker, and must keep it so.
	r.CanResume = r.Enrolled && serviceErr == nil && d.postureHolds()
	return r
}

// isWorkerStateCommand exempts the tray's poll from startup work: no CA trust,
// update check or log line every few seconds, and nothing outbound.
func isWorkerStateCommand(cmd *cobra.Command) bool {
	return cmd.CommandPath() == "citadel worker state"
}

var workerStateCmd = &cobra.Command{
	Use:   "state",
	Short: "Print the background worker's state as JSON",
	Long: `Print one JSON object with this PC's registration, the per-user background
worker, its sign-in autostart and its connection. It changes nothing and makes
no outbound call.`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		exe, err := citadelExecutable()
		if err != nil {
			return fmt.Errorf("resolve the citadel executable: %w", err)
		}
		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		return json.NewEncoder(cmd.OutOrStdout()).Encode(collectWorkerState(ctx, productionWorkerStateDeps(exe)))
	},
}

func init() { workerCmd.AddCommand(workerStateCmd) }
