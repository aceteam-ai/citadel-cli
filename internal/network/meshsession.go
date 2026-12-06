// internal/network/meshsession.go
// Cross-process mesh-session marker: lets `citadel status` (a separate,
// short-lived process) report what the long-running worker's tsnet session is
// actually doing, instead of asking its own fresh backend and printing
// "ONLINE" while the worker's control/map session is wedged (issue #1497).
package network

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Mesh session healer timing. The check interval is shared with callers that
// decide whether a worker's marker is still live; the marker throttle is kept
// here so the status freshness window and the writer cannot drift apart.
const (
	// MeshHealCheckInterval is how often the worker healer samples the mesh
	// session. It is also the granularity of the status freshness windows.
	MeshHealCheckInterval = 30 * time.Second

	// meshHealMarkerInterval is the maximum rate at which a healthy session
	// rewrites the on-disk marker. State changes are always written
	// immediately; healthy samples are coalesced to at most one write per
	// interval.
	meshHealMarkerInterval = time.Minute

	// meshHealStaleAfter is how long a session may be unhealthy before the
	// healer tries to re-dial it. A transient blip should not trigger a
	// re-dial; a stuck map session must.
	meshHealStaleAfter = 90 * time.Second

	// meshHealRetryBase and meshHealRetryMax bound the exponential backoff
	// between recovery attempts. The interval doubles after every attempt and
	// resets to zero on the first healthy sample, so a second outage waits the
	// full stale window again rather than inheriting the previous backoff.
	meshHealRetryBase = time.Minute
	meshHealRetryMax  = 15 * time.Minute

	// meshHealTickTimeout bounds every backend call made by one Tick, so a
	// hung LocalAPI request cannot wedge the healer forever.
	meshHealTickTimeout = 30 * time.Second

	// meshHealStopWait bounds how long Stop waits for the healer loop to
	// exit. It stays inside the worker's shutdown grace period.
	meshHealStopWait = 2 * time.Second

	// meshSessionMarkerRecent is how old a worker marker may be and still be
	// treated as live. It covers the marker throttle plus two check intervals
	// of scheduling jitter: with today's constants that is two minutes.
	meshSessionMarkerRecent = meshHealMarkerInterval + 2*MeshHealCheckInterval

	meshSessionMarkerFile = "mesh_session.json"
)

// MeshControlState is the status command's view of the worker's mesh control
// session. It is deliberately three-valued: a missing/stale marker must not be
// rendered as connected.
type MeshControlState string

const (
	// MeshControlUnknown means there is no live worker marker to judge: the
	// marker is missing, unreadable, or its last health check is too old.
	MeshControlUnknown MeshControlState = "unknown"
	// MeshControlConnected means the worker is live and its latest observation
	// was a healthy, online map session.
	MeshControlConnected MeshControlState = "connected"
	// MeshControlStale means the worker is live but its session is unhealthy
	// (UnhealthyFrom is set) or its last map update is too old.
	MeshControlStale MeshControlState = "stale"
)

// MeshSessionMarker is the worker-written snapshot of its mesh session. All
// times are UTC wall-clock times from the worker's injected clock.
type MeshSessionMarker struct {
	// LastCheckAt is the worker's most recent healer sample. A marker whose
	// LastCheckAt is older than meshSessionMarkerRecent means no live worker.
	LastCheckAt time.Time `json:"last_check_at"`
	// LastMapUpdateAt is the most recent healthy observation (Running and
	// Self.Online). It is the map session's liveness signal.
	LastMapUpdateAt time.Time `json:"last_map_update_at,omitempty"`
	// UnhealthyFrom is the start of the current unhealthy streak, or zero
	// when the last sample was healthy. It is what distinguishes a stuck
	// session from a merely old marker.
	UnhealthyFrom time.Time `json:"unhealthy_from,omitempty"`
	// BackendState is the last observed ipn state, for diagnostics only.
	BackendState string `json:"backend_state,omitempty"`
	// UpdatedAt is when this marker file was last written. The writer throttles
	// healthy rewrites against it.
	UpdatedAt time.Time `json:"updated_at"`
}

// LoadMeshSessionMarker reads the marker from dir. A missing, unreadable or
// malformed file returns nil: callers must render that as "unknown", never as
// connected. The marker contains no secrets.
func LoadMeshSessionMarker(dir string) *MeshSessionMarker {
	data, err := os.ReadFile(filepath.Join(dir, meshSessionMarkerFile))
	if err != nil || len(data) > 64*1024 {
		return nil
	}
	var marker MeshSessionMarker
	if json.Unmarshal(data, &marker) != nil || marker.LastCheckAt.IsZero() {
		return nil
	}
	return &marker
}

// MeshControlStateFor classifies a marker at an instant. Freshness is
// intentionally generous enough to survive the writer's one-minute throttle
// and one-second scheduling jitter, but an old marker always reads Unknown so
// `citadel status` never claims a dead worker is connected.
func MeshControlStateFor(marker *MeshSessionMarker, now time.Time) MeshControlState {
	if marker == nil || marker.LastCheckAt.IsZero() {
		return MeshControlUnknown
	}
	if now.Sub(marker.LastCheckAt) > meshSessionMarkerRecent {
		return MeshControlUnknown
	}
	if !marker.UnhealthyFrom.IsZero() {
		return MeshControlStale
	}
	if marker.LastMapUpdateAt.IsZero() || now.Sub(marker.LastMapUpdateAt) > meshSessionMarkerRecent {
		return MeshControlStale
	}
	return MeshControlConnected
}

// RecordMeshSessionObservation persists one healer observation. It is the only
// writer of the marker.
//
// Writes are coalesced: a state change (healthy <-> unhealthy, or a different
// backend state) is written immediately; otherwise a healthy observation is
// written at most once per meshHealMarkerInterval. Timestamps never move
// backwards, so a delayed or jittered later sample cannot make a newer marker
// look older. The file is written to a temp file in the same directory and
// renamed, so a concurrent reader sees either the old or the new marker.
func RecordMeshSessionObservation(dir string, observation MeshSessionMarker) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create mesh session marker directory: %w", err)
	}

	previous := LoadMeshSessionMarker(dir)
	next := observation
	if next.LastCheckAt.IsZero() {
		return fmt.Errorf("mesh session observation has no check time")
	}
	if previous != nil {
		if previous.LastCheckAt.After(next.LastCheckAt) {
			next.LastCheckAt = previous.LastCheckAt
		}
		if previous.LastMapUpdateAt.After(next.LastMapUpdateAt) {
			next.LastMapUpdateAt = previous.LastMapUpdateAt
		}
		if !previous.UnhealthyFrom.IsZero() && !next.UnhealthyFrom.IsZero() && previous.UnhealthyFrom.Before(next.UnhealthyFrom) {
			next.UnhealthyFrom = previous.UnhealthyFrom
		}
	}

	stateChanged := previous == nil ||
		previous.UnhealthyFrom.IsZero() != next.UnhealthyFrom.IsZero() ||
		previous.BackendState != next.BackendState
	due := previous == nil || previous.UpdatedAt.IsZero() ||
		next.LastCheckAt.Sub(previous.UpdatedAt) >= meshHealMarkerInterval
	if !stateChanged && !due {
		return nil
	}

	next.UpdatedAt = next.LastCheckAt
	data, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("marshal mesh session marker: %w", err)
	}
	f, err := os.CreateTemp(dir, ".mesh_session-*")
	if err != nil {
		return fmt.Errorf("create mesh session marker: %w", err)
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0644); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, meshSessionMarkerFile))
}
