package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/localviewer"
)

// controlWorker is a recording setupWorkerDeps for Pause and Resume.
func controlWorker(calls *[]string, goos string, registered, posture bool, st *localviewer.SetupWorker, releaseErr, startErr, stopErr error) setupWorkerDeps {
	return setupWorkerDeps{
		goos:            goos,
		offered:         func() bool { return false },
		registered:      func() bool { return registered },
		postureHolds:    func() bool { return posture },
		releaseNetwork:  func() error { *calls = append(*calls, "release"); return releaseErr },
		enableAutostart: func() error { *calls = append(*calls, "autostart"); return nil },
		start:           func(context.Context) error { *calls = append(*calls, "start"); return startErr },
		stop:            func() error { *calls = append(*calls, "stop"); return stopErr },
		state:           func() *localviewer.SetupWorker { return st },
	}
}

func TestPauseSetupWorker(t *testing.T) {
	boom := errors.New("x")
	running := &localviewer.SetupWorker{Running: true, Autostart: autostartOn}
	stopped := &localviewer.SetupWorker{Autostart: autostartOn}
	cases := []struct {
		name       string
		goos       string
		registered bool
		st         *localviewer.SetupWorker
		stopErr    error
		wantErr    bool
		wantOK     bool
		wantCalls  string
		wantMsg    string
	}{
		{"linux: guidance only", "linux", true, running, nil, false, true, "", workerPauseOtherOSCopy},
		{"not registered", "windows", false, running, nil, true, false, "", ""},
		{"unknown state", "windows", true, nil, nil, true, false, "", ""},
		{"already paused", "windows", true, stopped, nil, false, true, "", workerAlreadyPausedCopy},
		{"pauses", "windows", true, running, nil, false, true, "stop", workerPauseOKCopy},
		{"pauses on macOS", "darwin", true, running, nil, false, true, "stop", workerPauseOKCopy},
		{"stop fails", "windows", true, running, boom, false, false, "stop", workerPauseFailCopy},
	}
	for _, c := range cases {
		var calls []string
		// Posture is false throughout: pausing never needs it.
		res, err := pauseSetupWorker(controlWorker(&calls, c.goos, c.registered, false, c.st, nil, nil, c.stopErr))
		if (err != nil) != c.wantErr || res.OK != c.wantOK || strings.Join(calls, ",") != c.wantCalls || (c.wantMsg != "" && res.Message != c.wantMsg) {
			t.Errorf("%s: %+v %v %v", c.name, res, err, calls)
		}
		if strings.Contains(strings.Join(calls, ","), "autostart") {
			t.Errorf("%s: pause touched autostart", c.name)
		}
	}
}

func TestResumeSetupWorker(t *testing.T) {
	boom := errors.New("x")
	running := &localviewer.SetupWorker{Running: true, Autostart: autostartOff}
	stopped := &localviewer.SetupWorker{Autostart: autostartOff}
	cases := []struct {
		name                 string
		goos                 string
		registered, posture  bool
		st                   *localviewer.SetupWorker
		releaseErr, startErr error
		wantErr, wantOK      bool
		wantCalls            string
		wantStatus           string
	}{
		{"linux: guidance only", "linux", true, true, stopped, nil, nil, false, true, "", ""},
		{"not registered", "windows", false, true, stopped, nil, nil, true, false, "", ""},
		{"posture gone", "windows", true, false, stopped, nil, nil, true, false, "", ""},
		{"unknown state", "windows", true, true, nil, nil, nil, true, false, "", ""},
		{"already running", "windows", true, true, running, nil, nil, false, true, "", ""},
		{"resumes", "windows", true, true, stopped, nil, nil, false, true, "release,start", "ok,ok"},
		{"resumes on macOS", "darwin", true, true, stopped, nil, nil, false, true, "release,start", "ok,ok"},
		{"release fails: nothing starts", "windows", true, true, stopped, boom, nil, false, false, "release", "failed"},
		{"start fails", "windows", true, true, stopped, nil, boom, false, false, "release,start", "ok,failed"},
	}
	for _, c := range cases {
		var calls []string
		res, err := resumeSetupWorker(controlWorker(&calls, c.goos, c.registered, c.posture, c.st, c.releaseErr, c.startErr, nil))
		if (err != nil) != c.wantErr || res.OK != c.wantOK || strings.Join(calls, ",") != c.wantCalls || stepStatuses(res) != c.wantStatus {
			t.Errorf("%s: %+v %v %v", c.name, res, err, calls)
		}
	}
}

// TestSetupPagePausesAndResumesTheWorker drives both routes through the real
// server: the state offers them, Pause stops without touching autostart, and
// Resume works on a later visit (no offer from this page) only while the
// posture holds.
func TestSetupPagePausesAndResumesTheWorker(t *testing.T) {
	f := newSetupFixture(t)
	var calls []string
	f.mu.Lock()
	f.connected = true
	f.workerView = &localviewer.SetupWorker{Running: true, Autostart: autostartOn}
	f.worker.releaseNetwork = func() error { calls = append(calls, "release"); return nil }
	f.worker.enableAutostart = func() error { calls = append(calls, "autostart"); return nil }
	f.worker.start = func(context.Context) error {
		calls = append(calls, "start")
		f.workerView = &localviewer.SetupWorker{Running: true, Autostart: autostartOn}
		return nil
	}
	f.worker.stop = func() error {
		calls = append(calls, "stop")
		f.workerView = &localviewer.SetupWorker{Running: false, Autostart: autostartOn}
		return nil
	}
	f.mu.Unlock()

	code, body := f.enrollCall(http.MethodGet, "/api/setup/state", nil)
	if code != http.StatusOK || !strings.Contains(body, `"worker_control":true`) {
		t.Fatalf("state: %d %s", code, body)
	}
	if r := f.do("POST", "/api/setup/worker/pause", `{}`, f.good(), true); r.StatusCode != http.StatusBadRequest || len(calls) != 0 {
		t.Fatalf("pause without confirmation: %d %v", r.StatusCode, calls)
	}
	code, body = f.enrollCall("POST", "/api/setup/worker/pause", nil)
	var res localviewer.SetupActionResult
	if err := json.Unmarshal([]byte(body), &res); err != nil || code != http.StatusOK || !res.OK || strings.Join(calls, ",") != "stop" {
		t.Fatalf("pause: %d %s %v", code, body, calls)
	}

	// No posture yet: resume refuses before any step.
	calls = nil
	if code, _ := f.enrollCall("POST", "/api/setup/worker/resume", nil); code != http.StatusConflict || len(calls) != 0 {
		t.Fatalf("resume without the posture: %d %v", code, calls)
	}
	if err := writeSetupPosture(f.nodeDir, f.meetingDir); err != nil {
		t.Fatal(err)
	}
	code, body = f.enrollCall("POST", "/api/setup/worker/resume", nil)
	res = localviewer.SetupActionResult{}
	if err := json.Unmarshal([]byte(body), &res); err != nil || code != http.StatusOK || !res.OK || strings.Join(calls, ",") != "release,start" {
		t.Fatalf("resume: %d %s %v", code, body, calls)
	}

	// A disconnected PC has nothing to pause or resume.
	f.mu.Lock()
	f.connected = false
	f.mu.Unlock()
	calls = nil
	for _, p := range []string{"/api/setup/worker/pause", "/api/setup/worker/resume"} {
		if code, _ := f.enrollCall("POST", p, nil); code != http.StatusConflict || len(calls) != 0 {
			t.Fatalf("%s on a disconnected PC: %d %v", p, code, calls)
		}
	}
}
