package cmd

import (
	"errors"
	"strings"
	"testing"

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
