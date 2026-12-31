package cmd

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/localaudit"
	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse"
	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/service"
)

func TestSetupCheckReasonsAndTones(t *testing.T) {
	on := service.UserAutostartStatus{Set: true, PointsAtThis: true, Exe: "x"}
	disabled, elsewhere := on, on
	disabled.DisabledByUser = true
	elsewhere.PointsAtThis = false
	type want struct{ reason, tone string }
	for _, tc := range []struct {
		name              string
		uw                userWorkerState
		autostart, worker want
	}{
		{"on", userWorkerState{Autostart: on, Running: true}, want{"", "ok"}, want{"", "ok"}},
		{"off", userWorkerState{}, want{"autostart_off", "off"}, want{"worker_off", "off"}},
		{"disabled", userWorkerState{Autostart: disabled, Running: true}, want{"autostart_disabled_by_user", "attention"}, want{"", "ok"}},
		{"elsewhere", userWorkerState{Autostart: elsewhere, Running: true}, want{"autostart_elsewhere", "attention"}, want{"", "ok"}},
		{"unreadable", userWorkerState{AutostartErr: errors.New("x"), Running: true}, want{"autostart_unknown", "note"}, want{"", "ok"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks, _ := collectLocalDoctor(localDoctorDeps{
				discover:   func() (platform.BrowserInfo, error) { return platform.BrowserInfo{Kind: "chrome"}, nil },
				launchTest: func() (string, string, error) { return "", "", platform.ErrBrowserAutomationBlocked },
				bindTest:   func() error { return nil },
				vault:      func() (bool, error) { return false, nil },
				owner:      func() error { return nil },
				audit:      func() (localaudit.VerifyResult, error) { return localaudit.VerifyResult{}, nil },
				uploads:    func() localcobrowse.UploadStatus { return localcobrowse.UploadStatus{} },
				userWorker: func() userWorkerState { return tc.uw },
			})
			got := map[string]localviewer.SetupCheck{}
			for _, c := range checks {
				s := setupCheck(c)
				got[s.ID] = s
			}
			for id, w := range map[string]want{
				"autostart": tc.autostart, "worker": tc.worker,
				"test_launch": {"policy_blocked", "problem"}, "uploads": {"uploads_off", "off"}, "viewer_port": {"", "ok"},
			} {
				if g := got[id]; g.Reason != w.reason || g.Tone != w.tone {
					t.Errorf("%s: got %q %q, want %+v", id, g.Reason, g.Tone, w)
				}
			}
		})
	}
	if c := setupCheck(localDoctorCheck{Status: "note", What: "Worker log", Reason: workerCheckReason("Worker log", userWorkerState{})}); c.Tone != "attention" || c.ID != "worker_log" {
		t.Fatalf("worker log: %+v", c)
	}
}

func TestSetupWorkerViewIsNilWhenNotKnown(t *testing.T) {
	broken := userWorkerState{AutostartErr: errors.New("x"), Running: true}
	if v := setupWorkerView("darwin", broken); v != nil {
		t.Fatalf("unreadable launchd: %+v", v)
	}
	if v := setupWorkerView("windows", broken); v == nil || !v.Running || v.Autostart != autostartUnknown {
		t.Fatalf("the supervisor lock is known without the Run value: %+v", v)
	}
	if v := productionSetupWorkerState("linux", "citadel"); v != nil {
		t.Fatalf("linux has no per-user worker: %+v", v)
	}
}

func TestSetupStateIsLiveAndStructured(t *testing.T) {
	f := newSetupFixture(t)
	read := func() (st struct {
		Connection localviewer.SetupConnection `json:"connection"`
		Worker     *localviewer.SetupWorker    `json:"worker"`
		Version    string                      `json:"version"`
		Host       string                      `json:"host"`
	}) {
		r := f.do("GET", "/api/setup/state", "", f.good(), true)
		if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if st := read(); st.Connection.Registered || st.Worker != nil || st.Version != Version || st.Host != "browser" {
		t.Fatalf("local-only: %+v", st)
	}
	f.mu.Lock()
	f.connected = true
	f.workerView = &localviewer.SetupWorker{Running: true, Autostart: autostartOn}
	f.mu.Unlock()
	st := read()
	if !st.Connection.Registered || st.Connection.NodeName != "demo-node" || st.Connection.OrgName != "Demo Org" {
		t.Fatalf("connected: %+v", st.Connection)
	}
	if st.Worker == nil || !st.Worker.Running || st.Worker.Autostart != autostartOn {
		t.Fatalf("worker: %+v", st.Worker)
	}
}
