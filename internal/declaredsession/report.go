package declaredsession

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

// Report is the node's summary of its host-process declared sessions, printed
// by `citadel sessions status` and carried by the heartbeat. Every string is a
// declared name or a fixed vocabulary, except the holder's release version.
type Report struct {
	// ConfigError means sessions.yaml does not load. Sessions then holds the
	// last good set, as observed now.
	ConfigError bool            `json:"config_error,omitempty"`
	Sessions    []SessionReport `json:"sessions"`
}

type SessionReport struct {
	Name    string `json:"name"`
	Harness string `json:"harness,omitempty"`
	Class   string `json:"class,omitempty"`
	Mode    string `json:"mode,omitempty"`
	// State is the manager's classification, including drift and faults.
	State string `json:"state"`
	// Phase is the live holder's own phase when State says something else,
	// such as a drifted session that is also in restart_wait.
	Phase         string      `json:"phase,omitempty"`
	PID           int         `json:"pid,omitempty"`
	UptimeSeconds int64       `json:"uptime_s,omitempty"`
	Restarts      uint64      `json:"restarts"`
	LastExit      *ExitReport `json:"last_exit,omitempty"`
	Viewers       *int        `json:"viewers,omitempty"`
	HolderVersion string      `json:"holder_version,omitempty"`
}

type ExitReport struct {
	Code   int       `json:"code"`
	Signal int       `json:"signal,omitempty"`
	At     time.Time `json:"at"`
}

const stateOrphan = "orphan"

func reportSession(d Declaration, status ManagedStatus, now time.Time) SessionReport {
	out := SessionReport{Name: d.Name, Harness: d.Harness, Class: d.Class, Mode: d.Mode, State: status.Classification, Restarts: status.State.RestartCount}
	if exit := status.State.LastExit; exit != nil {
		out.LastExit = &ExitReport{Code: exit.Code, Signal: exit.Signal, At: exit.ObservedAt}
	}
	if !status.Live {
		return out // A stored PID or start time proves nothing about now.
	}
	if status.State.Phase != status.Classification {
		out.Phase = status.State.Phase
	}
	out.PID, out.Viewers, out.HolderVersion = status.State.Child.PID, status.Viewers, status.State.BinaryVersion
	out.UptimeSeconds = max(int64(now.Sub(status.State.StartedAt)/time.Second), 0)
	return out
}

func newReport(sessions []SessionReport, configError bool) *Report {
	if len(sessions) == 0 && !configError {
		return nil
	}
	if sessions == nil {
		sessions = []SessionReport{}
	}
	return &Report{ConfigError: configError, Sessions: sessions}
}

// Report observes every declared host-process session once, changing nothing.
// The error only says the configuration did not load; the report stays valid.
func (m *Manager) Report(ctx context.Context) (*Report, error) {
	snapshot, err := m.store.LoadConfig()
	if err != nil {
		return newReport(nil, true), err
	}
	sessions := []SessionReport{}
	for _, d := range snapshot.Sessions {
		if d.IsContainer() {
			continue
		}
		status, _ := m.Observe(ctx, d)
		sessions = append(sessions, reportSession(d, status, time.Now()))
	}
	return &Report{Sessions: append(sessions, m.Orphans(ctx, snapshot)...)}, nil
}

// Orphans reports holders whose declaration is gone but whose exact scope is
// still live. They are reported only: removing a declaration is not a stop.
func (m *Manager) Orphans(ctx context.Context, declared Snapshot) []SessionReport {
	entries, err := os.ReadDir(filepath.Join(m.store.root, "sessions"))
	if err != nil {
		return nil
	}
	var out []SessionReport
	for _, entry := range entries {
		if _, known := declared.Lookup(entry.Name()); known || !entry.IsDir() || len(out) >= MaxSessions {
			continue
		}
		unit, err := ScopeName(entry.Name())
		if err != nil {
			continue
		}
		scope, err := m.ops.inspect(ctx, unit)
		if err == nil && (scope.Scope.Name != "" || len(scope.Members) != 0) {
			out = append(out, SessionReport{Name: entry.Name(), State: stateOrphan})
		}
	}
	return out
}
