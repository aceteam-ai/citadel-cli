package cmd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
	"github.com/aceteam-ai/citadel-cli/internal/service"
	"github.com/aceteam-ai/citadel-cli/internal/update"
)

// Tests named TestSupervisedByUserSupervisor* also run in the windows-latest
// per-user worker step.

func withMachineService(t *testing.T, active bool, err error) {
	t.Helper()
	old := machineServiceActive
	t.Cleanup(func() { machineServiceActive = old })
	machineServiceActive = func() (bool, error) { return active, err }
}

func TestSupervisedByUserSupervisorWorkerState(t *testing.T) {
	oldVersion := Version
	t.Cleanup(func() { Version = oldVersion })
	Version = "v2.0.0"
	dir := t.TempDir()
	stopped := userWorkerState{Autostart: service.UserAutostartStatus{Set: true, PointsAtThis: true}}
	running := stopped
	running.Running, running.SupervisorPID = true, 4242
	answer := func(mode string, connected string) sessionStatusRequester {
		return func(context.Context, string) (*http.Response, error) {
			body := `{"mode":"` + mode + `","connected":` + connected + `,"version":"v2.0.0","pid":7,"uptime_seconds":1}`
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
	}
	silent := func(context.Context, string) (*http.Response, error) { return nil, errors.New("no session") }

	for _, tc := range []struct {
		name              string
		goos              string
		enrolled, posture bool
		service           bool
		serviceErr        error
		dirErr            error
		uw                userWorkerState
		session           sessionStatusRequester
		want              string // the JSON without version, log_dir and update
	}{
		{"local mode only", "windows", false, false, false, nil, nil, userWorkerState{}, silent,
			`{"enrolled":false,"machine_service":false,"worker":{"running":false,"autostart":"off","connected":null},"can_resume":false}`},
		{"paused", "windows", true, true, false, nil, nil, stopped, silent,
			`{"enrolled":true,"machine_service":false,"worker":{"running":false,"autostart":"on","connected":null},"can_resume":true}`},
		{"posture not saved", "windows", true, false, false, nil, nil, stopped, silent,
			`{"enrolled":true,"machine_service":false,"worker":{"running":false,"autostart":"on","connected":null},"can_resume":false}`},
		{"online", "windows", true, true, false, nil, nil, running, answer("worker", "true"),
			`{"enrolled":true,"machine_service":false,"worker":{"running":true,"supervisor_pid":4242,"autostart":"on","connected":true},"can_resume":false}`},
		{"offline", "windows", true, true, false, nil, nil, running, answer("worker", "false"),
			`{"enrolled":true,"machine_service":false,"worker":{"running":true,"supervisor_pid":4242,"autostart":"on","connected":false},"can_resume":false}`},
		{"worker does not answer", "windows", true, true, false, nil, nil, running, silent,
			`{"enrolled":true,"machine_service":false,"worker":{"running":true,"supervisor_pid":4242,"autostart":"on","connected":null},"can_resume":false}`},
		{"another session answers", "windows", true, true, false, nil, nil, running, answer("presence", "true"),
			`{"enrolled":true,"machine_service":false,"worker":{"running":true,"supervisor_pid":4242,"autostart":"on","connected":null},"can_resume":false}`},
		{"administrator service", "windows", true, true, true, nil, nil, stopped, silent,
			`{"enrolled":true,"machine_service":true,"worker":{"running":false,"autostart":"on","connected":null},"can_resume":false}`},
		{"service not readable", "windows", true, true, false, errors.New("denied"), nil, stopped, silent,
			`{"enrolled":true,"machine_service":false,"worker":{"running":false,"autostart":"on","connected":null},"can_resume":false}`},
		{"node dir of another user", "windows", true, true, false, nil, service.ErrUserWorkerDirUntrusted, running, silent,
			`{"enrolled":true,"machine_service":false,"worker":null,"can_resume":false}`},
		{"linux", "linux", true, true, false, nil, nil, running, silent,
			`{"enrolled":true,"machine_service":false,"worker":null,"can_resume":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withMachineService(t, tc.service, tc.serviceErr)
			r := collectWorkerState(context.Background(), workerStateDeps{
				goos:         tc.goos,
				enrolled:     func() bool { return tc.enrolled },
				postureHolds: func() bool { return tc.posture },
				nodeDir:      func() (string, error) { return dir, tc.dirErr },
				read:         func(string) userWorkerState { return tc.uw },
				session:      tc.session,
				updates:      func() (*update.State, error) { return nil, update.ErrStateCorrupt },
			})
			if wantLogs := tc.goos == "windows" && tc.dirErr == nil; (r.LogDir == filepath.Join(dir, "logs")) != wantLogs {
				t.Errorf("log dir = %q", r.LogDir)
			}
			r.LogDir = ""
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Replace(string(raw), `"version":"v2.0.0",`, "", 1); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestSupervisedByUserSupervisorWorkerStateUpdate(t *testing.T) {
	oldVersion := Version
	t.Cleanup(func() { Version = oldVersion })
	Version = "v2.0.0"
	withMachineService(t, false, nil)
	for _, tc := range []struct {
		st   update.State
		want string
	}{
		{update.State{AutoUpdate: true, AvailableUpdate: "v2.1.0"}, "v2.1.0"},
		{update.State{AutoUpdate: false, AvailableUpdate: "v2.1.0"}, ""},
		{update.State{AutoUpdate: true, AvailableUpdate: "v1.9.0"}, ""},
		{update.State{AutoUpdate: true}, ""},
	} {
		r := collectWorkerState(context.Background(), workerStateDeps{
			goos: "linux", enrolled: func() bool { return false },
			updates: func() (*update.State, error) { return &tc.st, nil },
		})
		if r.UpdateAvailable != tc.want {
			t.Errorf("%+v: update = %q, want %q", tc.st, r.UpdateAvailable, tc.want)
		}
	}
}

// TestSupervisedByUserSupervisorLauncherRefusesMachineService pins the launcher
// refusal: it returns before it opens the background log or starts anything.
func TestSupervisedByUserSupervisorLauncherRefusesMachineService(t *testing.T) {
	oldDir := userWorkerNodeDir
	t.Cleanup(func() { userWorkerNodeDir = oldDir })
	for name, set := range map[string]func(*testing.T){
		"active":     func(t *testing.T) { withMachineService(t, true, nil) },
		"unreadable": func(t *testing.T) { withMachineService(t, false, errors.New("denied")) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			userWorkerNodeDir = func() (string, error) { return dir, nil }
			set(t)
			if code := runWorkLauncher(); code != 1 {
				t.Fatalf("code = %d, want a refusal", code)
			}
			if _, err := os.Stat(filepath.Dir(backgroundLogPath(dir))); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the refused launcher went on to open its log: %v", err)
			}
		})
	}
}

func TestSetupEnrollProgressReportsStageChangesOnly(t *testing.T) {
	var mu sync.Mutex
	st := localviewer.SetupEnrollState{Stage: setupEnrollIdle}
	set := func(next localviewer.SetupEnrollState) {
		mu.Lock()
		defer mu.Unlock()
		st = next
	}
	reader, writer := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		reportSetupProgress(ctx, writer, func() localviewer.SetupEnrollState {
			mu.Lock()
			defer mu.Unlock()
			return st
		}, time.Millisecond)
	}()
	lines := bufio.NewScanner(reader)
	for _, step := range []struct {
		st   localviewer.SetupEnrollState
		want string
	}{
		{localviewer.SetupEnrollState{Stage: setupEnrollWaiting, UserCode: "ABCD-1234", VerificationURL: "https://auth.example.test/x"},
			`{"enroll_stage":"waiting","posture_retry":false}`},
		{localviewer.SetupEnrollState{Stage: setupEnrollConnected, NodeName: "node", PostureRetry: true},
			`{"enroll_stage":"connected","posture_retry":true}`},
		{localviewer.SetupEnrollState{Stage: setupEnrollConnected}, `{"enroll_stage":"connected","posture_retry":false}`},
	} {
		set(step.st)
		if !lines.Scan() || lines.Text() != step.want {
			t.Fatalf("line = %q, want %q", lines.Text(), step.want)
		}
	}
	// An app that stopped reading ends the reporter.
	_ = reader.Close()
	set(localviewer.SetupEnrollState{Stage: setupEnrollIdle})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the reporter outlived its reader")
	}
	cancel()
}
