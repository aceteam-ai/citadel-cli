package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
	"github.com/aceteam-ai/citadel-cli/internal/update"
)

func TestSetupWorkerUpdatePreference(t *testing.T) {
	for _, goos := range []string{"windows", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			var calls []string
			state := update.State{}
			capable := true
			writeErr := error(nil)
			d := &setupUpdateDeps{
				state: func() (*update.State, error) { copy := state; return &copy, nil },
				capability: func() update.SelfUpdateCapability {
					if capable {
						return update.SelfUpdateCapability{State: update.SelfUpdateAvailable}
					}
					return update.SelfUpdateCapability{State: update.SelfUpdatePrivileged}
				},
				enable: func() (bool, error) {
					calls = append(calls, "update")
					if writeErr != nil {
						return false, writeErr
					}
					if !state.AutoUpdateConfigured {
						state.AutoUpdate, state.AutoUpdateConfigured = true, true
					}
					return state.AutoUpdate, nil
				},
				disable: func() error { state.AutoUpdate, state.AutoUpdateConfigured = false, true; return nil },
			}
			worker := recordWorker(&calls, goos, true, true, nil, nil, nil)
			worker.keepUpdated = d.start
			res, err := startSetupWorker(worker)
			if err != nil || !res.OK || !state.AutoUpdate || strings.Join(calls, ",") != "release,autostart,update,start" {
				t.Fatalf("start: %+v %v %v %+v", res, err, calls, state)
			}
			if res.Steps[2].Name != setupUpdateStep || res.Steps[2].Status != stepOK {
				t.Fatal(res)
			}
			if _, err := d.turnOff(); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				if d.view().Enabled || state.AutoUpdate {
					t.Fatal("view re-enabled updates")
				}
			}
			if res, err = startSetupWorker(worker); err != nil || !res.OK || state.AutoUpdate || res.Steps[2].Status != stepSkipped {
				t.Fatalf("retry replaced off choice: %+v %v", res, err)
			}
			capable = false
			calls = nil
			res, err = startSetupWorker(worker)
			if err != nil || !res.OK || res.Steps[2].Status != stepSkipped || strings.Contains(strings.Join(calls, ","), "update") {
				t.Fatalf("incapable: %+v %v %v", res, err, calls)
			}
			capable = true
			writeErr = errors.New("synthetic private detail")
			res, err = startSetupWorker(worker)
			if err != nil || res.OK || res.Steps[2].Status != stepFailed || res.Steps[3].Status != stepOK || strings.Contains(res.Steps[2].Message, "private detail") {
				t.Fatalf("write failure: %+v %v", res, err)
			}
			worker.offered = func() bool { return false }
			calls = nil
			if _, err = startSetupWorker(worker); err == nil || len(calls) != 0 {
				t.Fatal("refusal ran side effects")
			}
		})
	}
}

func TestSetupUpdateErrorsUseFixedCopy(t *testing.T) {
	d := &setupUpdateDeps{state: func() (*update.State, error) { return nil, errors.New("private detail") }, disable: func() error { return errors.New("private detail") }}
	if st := d.view(); st.Available || strings.Contains(st.Message, "private detail") {
		t.Fatal(st)
	}
	if _, err := d.turnOff(); err == nil || strings.Contains(err.Error(), "private detail") {
		t.Fatal(err)
	}
}

func TestManualUserWorkerUpdateNotice(t *testing.T) {
	for _, goos := range []string{"windows", "darwin", "linux"} {
		var out bytes.Buffer
		printManualUserWorkerUpdateNotice(&out, goos)
		// Windows finds and names the per-user supervisor in the restart gate
		// instead (citadel-cli#1900), so only macOS prints this notice.
		if goos != "darwin" {
			if out.Len() != 0 {
				t.Fatal(out.String())
			}
			continue
		}
		for _, want := range []string{"OLD version", "citadel worker stop", "current tasks finish", "sign out", "citadel worker start"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("%s missing %q: %s", goos, want, out.String())
			}
		}
	}
}

func TestSetupUpdatePreferenceWiring(t *testing.T) {
	home := t.TempDir()
	useCmdFixtureHome(t, home)
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA"} {
		t.Setenv(key, home)
	}
	deps := productionSetupUpdateDeps()
	// State persistence is real but confined to a temporary home; the binary
	// capability probe and all worker/network effects are fakes.
	deps.capability = func() update.SelfUpdateCapability {
		return update.SelfUpdateCapability{State: update.SelfUpdateAvailable}
	}
	deps.workerCapability = deps.capability
	f := newSetupFixture(t, deps)
	f.worker.releaseNetwork = func() error { return nil }
	f.worker.enableAutostart = func() error { return nil }
	f.worker.start = func(context.Context) error { return nil }
	read := func(want bool) {
		r := f.do("GET", "/api/setup/state", "", f.good(), true)
		var st struct {
			AutoUpdate       localviewer.SetupUpdateState `json:"auto_update"`
			WorkerAutoUpdate localviewer.SetupUpdateState `json:"worker_auto_update"`
		}
		if err := json.NewDecoder(r.Body).Decode(&st); err != nil || !st.AutoUpdate.Available || st.AutoUpdate.Enabled != want {
			t.Fatalf("view %+v %v", st, err)
		}
		workerState, err := update.LoadState()
		if err != nil || !st.WorkerAutoUpdate.Available || st.WorkerAutoUpdate.Enabled != workerState.AutoUpdate {
			t.Fatalf("worker update view %+v, state %+v, %v", st.WorkerAutoUpdate, workerState, err)
		}
	}
	read(true)
	if _, err := os.Stat(update.GetStateFilePath()); !os.IsNotExist(err) {
		t.Fatalf("view wrote state: %v", err)
	}
	f.setEnroll(connectedEnroll)
	var seen []string
	f.enrollCall("POST", "/api/setup/enroll/start", &seen)
	f.waitEnroll(&seen, stageIs(setupEnrollConnected))
	f.mu.Lock()
	f.connected = true
	f.mu.Unlock()
	if _, err := os.Stat(update.GetStateFilePath()); !os.IsNotExist(err) {
		t.Fatalf("enrollment wrote update state: %v", err)
	}
	if code, body := f.enrollCall("POST", "/api/setup/worker/start", nil); code != http.StatusOK {
		t.Fatalf("start: %d %s", code, body)
	}
	read(true)
	if workerState, err := update.LoadState(); err != nil || !workerState.AutoUpdate {
		t.Fatalf("worker update preference = %+v, %v", workerState, err)
	}
	if code, body := f.enrollCall("POST", "/api/setup/update/disable", nil); code != http.StatusOK {
		t.Fatalf("off: %d %s", code, body)
	}
	read(false)
	if workerState, err := update.LoadState(); err != nil || !workerState.AutoUpdate {
		t.Fatalf("local off changed worker preference: %+v, %v", workerState, err)
	}
	if code, body := f.enrollCall("POST", "/api/setup/update/worker/disable", nil); code != http.StatusOK {
		t.Fatalf("worker off: %d %s", code, body)
	}
	if workerState, err := update.LoadState(); err != nil || workerState.AutoUpdate {
		t.Fatalf("worker off preference was not saved: %+v, %v", workerState, err)
	}
	read(false)
	if code, body := f.enrollCall("POST", "/api/setup/update/worker/enable", nil); code != http.StatusOK {
		t.Fatalf("worker on: %d %s", code, body)
	}
	if workerState, err := update.LoadState(); err != nil || !workerState.AutoUpdate {
		t.Fatalf("worker on preference was not saved: %+v, %v", workerState, err)
	}
	read(false)
	if code, body := f.enrollCall("POST", "/api/setup/worker/start", nil); code != http.StatusOK {
		t.Fatalf("retry: %d %s", code, body)
	}
	read(false)
	f.mu.Lock()
	f.disconnect = recordDisconnect(new([]string), nil, nil, nil, true, logoutOutcome{})
	f.mu.Unlock()
	if code, body := f.enrollCall("POST", "/api/setup/disconnect", nil); code != http.StatusOK {
		t.Fatalf("disconnect: %d %s", code, body)
	}
	read(false)
}
