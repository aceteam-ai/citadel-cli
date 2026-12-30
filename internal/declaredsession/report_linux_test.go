//go:build linux

package declaredsession

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReportProjectsLiveSessionWithoutPrivateData(t *testing.T) {
	yaml := strings.Replace(hostYAML, "[/bin/sh]", "[/bin/sh, private-argument]", 1) + "    class: build\n    env: {SOME_KEY: private-value}\n"
	f := newReconcileFixture(t, yaml)
	if f.r.Latest() != nil {
		t.Fatal("a report exists before the first pass")
	}
	f.pass(0)
	f.live.Child = ProcessIdentity{PID: 4242}
	f.live.RestartCount = 3
	f.live.LastExit = &Exit{Code: 7, ObservedAt: time.Now()}
	f.pass(time.Hour)
	report := f.r.Latest()
	if report == nil || report.ConfigError || len(report.Sessions) != 1 {
		t.Fatalf("%+v", report)
	}
	got := report.Sessions[0]
	if got.Name != "fixture" || got.Class != "build" || got.Mode != "interactive" || got.State != "running" || got.PID != 4242 || got.UptimeSeconds < 3500 ||
		got.Restarts != 3 || got.LastExit == nil || got.LastExit.Code != 7 || got.Viewers == nil || *got.Viewers != 2 || got.HolderVersion != "v1" {
		t.Fatalf("%+v", got)
	}
	raw, err := json.Marshal(report)
	if err != nil || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "SOME_KEY") || strings.Contains(string(raw), "/") {
		t.Fatalf("report carries private data: %s %v", raw, err)
	}
	f.edit(strings.Replace(yaml, "cwd: /tmp", "cwd: /", 1))
	f.live.Phase = "restart_wait"
	f.pass(time.Hour)
	if got := f.r.Latest().Sessions[0]; got.State != "config_drift" || got.Phase != "restart_wait" {
		t.Fatalf("%+v", got)
	}
	f.powerLoss()
	status, _ := f.manager.Status(context.Background(), "fixture")
	if got := reportSession(Declaration{}, status, time.Now()); got.PID != 0 || got.UptimeSeconds != 0 || got.Viewers != nil || got.HolderVersion != "" {
		t.Fatalf("dead holder reported as live: %+v", got)
	}
}

func TestReportKeepsLastGoodSessionsOnConfigError(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	f.pass(0)
	f.edit("sessions: [broken")
	f.pass(0)
	report := f.r.Latest()
	if report == nil || !report.ConfigError || len(report.Sessions) != 1 || report.Sessions[0].State != "running" {
		t.Fatalf("%+v", report)
	}
	if direct, err := f.manager.Report(context.Background()); err == nil || !direct.ConfigError || direct.Sessions == nil {
		t.Fatal("status hid the configuration error")
	}
}

func TestReportOrphansOnlyWithLiveScope(t *testing.T) {
	f := newReconcileFixture(t, hostYAML)
	f.pass(0)
	if err := os.WriteFile(filepath.Join(f.manager.store.NodeDir(), "sessions", "notes"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.edit("sessions: []\n")
	f.pass(0)
	if report := f.r.Latest(); report == nil || len(report.Sessions) != 1 || report.Sessions[0].State != stateOrphan || f.live == nil {
		t.Fatalf("%+v", report)
	}
	f.end("stopped")
	f.pass(0)
	if report := f.r.Latest(); report != nil {
		t.Fatalf("finished session still reported: %+v", report)
	}
}

func TestClassIsOptionalAndClosed(t *testing.T) {
	plain, err := DecodeConfig([]byte(hostYAML))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(plain.Sessions[0])
	if strings.Contains(string(raw), "class") {
		t.Fatal("an absent class changes existing revisions")
	}
	if _, err := DecodeConfig([]byte(hostYAML + "    class: light\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeConfig([]byte(hostYAML + "    class: heavy\n")); err == nil {
		t.Fatal("unknown class accepted")
	}
}
