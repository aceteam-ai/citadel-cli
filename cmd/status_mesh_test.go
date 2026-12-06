package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

func TestPrintMeshControlPlane(t *testing.T) {
	now := time.Date(2026, 10, 27, 21, 0, 0, 0, time.UTC)

	t.Run("connected", func(t *testing.T) {
		dir := t.TempDir()
		if err := network.RecordMeshSessionObservation(dir, network.MeshSessionMarker{
			LastCheckAt:     now,
			LastMapUpdateAt: now.Add(-15 * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		printMeshControlPlane(&out, dir, now)
		got := out.String()
		for _, want := range []string{"Control plane", "connected", "last map update"} {
			if !strings.Contains(got, want) {
				t.Fatalf("output %q missing %q", got, want)
			}
		}
	})

	t.Run("stale", func(t *testing.T) {
		dir := t.TempDir()
		if err := network.RecordMeshSessionObservation(dir, network.MeshSessionMarker{
			LastCheckAt:     now,
			LastMapUpdateAt: now.Add(-4 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		printMeshControlPlane(&out, dir, now)
		got := out.String()
		if !strings.Contains(got, "Control plane") || !strings.Contains(got, "STALE") {
			t.Fatalf("stale output = %q", got)
		}
	})

	t.Run("unknown without marker", func(t *testing.T) {
		var out bytes.Buffer
		printMeshControlPlane(&out, t.TempDir(), now)
		got := out.String()
		if !strings.Contains(got, "unknown") || !strings.Contains(got, "no live worker") {
			t.Fatalf("unknown output = %q", got)
		}
	})

	t.Run("unknown with stale worker marker", func(t *testing.T) {
		dir := t.TempDir()
		if err := network.RecordMeshSessionObservation(dir, network.MeshSessionMarker{
			LastCheckAt:     now.Add(-3 * time.Minute),
			LastMapUpdateAt: now.Add(-3 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		printMeshControlPlane(&out, dir, now)
		got := out.String()
		if !strings.Contains(got, "unknown") || !strings.Contains(got, "worker last checked") {
			t.Fatalf("stale worker output = %q", got)
		}
	})
}

func TestGatherStatusDataReportsConnectedMeshControl(t *testing.T) {
	dir := network.GetNodeConfigDir()
	markerPath := filepath.Join(dir, "mesh_session.json")
	t.Cleanup(func() { _ = os.Remove(markerPath) })
	_ = os.Remove(markerPath)

	now := time.Now()
	if err := network.RecordMeshSessionObservation(dir, network.MeshSessionMarker{
		LastCheckAt:     now,
		LastMapUpdateAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	data, err := gatherStatusData()
	if err != nil {
		t.Fatalf("gather status: %v", err)
	}
	if !data.MeshControlConnected || data.MeshControlState != string(network.MeshControlConnected) {
		t.Fatalf("mesh control = connected:%t state:%q, want true/connected",
			data.MeshControlConnected, data.MeshControlState)
	}
	if data.MeshControlLastCheckAt.IsZero() || data.MeshControlLastMapUpdateAt.IsZero() {
		t.Fatalf("mesh control times not populated: %+v", data)
	}
}

func TestGatherStatusDataReportsStaleMeshControl(t *testing.T) {
	dir := network.GetNodeConfigDir()
	markerPath := filepath.Join(dir, "mesh_session.json")
	t.Cleanup(func() { _ = os.Remove(markerPath) })
	_ = os.Remove(markerPath)

	now := time.Now()
	if err := network.RecordMeshSessionObservation(dir, network.MeshSessionMarker{
		LastCheckAt:     now,
		LastMapUpdateAt: now.Add(-5 * time.Minute),
		UnhealthyFrom:   now.Add(-5 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	data, err := gatherStatusData()
	if err != nil {
		t.Fatalf("gather status: %v", err)
	}
	if data.MeshControlConnected || data.MeshControlState != string(network.MeshControlStale) {
		t.Fatalf("mesh control = connected:%t state:%q, want false/stale",
			data.MeshControlConnected, data.MeshControlState)
	}
}

func TestGatherStatusDataReportsUnknownMeshControl(t *testing.T) {
	cases := []struct {
		name  string
		write func(t *testing.T, dir string, now time.Time)
	}{
		{
			name:  "no marker file",
			write: func(*testing.T, string, time.Time) {},
		},
		{
			name: "marker from a dead worker",
			write: func(t *testing.T, dir string, now time.Time) {
				t.Helper()
				if err := network.RecordMeshSessionObservation(dir, network.MeshSessionMarker{
					LastCheckAt:     now.Add(-3 * time.Minute),
					LastMapUpdateAt: now.Add(-3 * time.Minute),
				}); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := network.GetNodeConfigDir()
			markerPath := filepath.Join(dir, "mesh_session.json")
			t.Cleanup(func() { _ = os.Remove(markerPath) })
			_ = os.Remove(markerPath)

			tc.write(t, dir, time.Now())

			data, err := gatherStatusData()
			if err != nil {
				t.Fatalf("gather status: %v", err)
			}
			if data.MeshControlConnected || data.MeshControlState != string(network.MeshControlUnknown) {
				t.Fatalf("mesh control = connected:%t state:%q, want false/unknown",
					data.MeshControlConnected, data.MeshControlState)
			}
			raw, err := json.Marshal(data)
			if err != nil {
				t.Fatalf("marshal status: %v", err)
			}
			for _, want := range []string{`"meshControlConnected":false`, `"meshControlState":"unknown"`} {
				if !strings.Contains(string(raw), want) {
					t.Fatalf("status JSON missing %s: %s", want, raw)
				}
			}
		})
	}
}

func TestMeshPlatformHealthy(t *testing.T) {
	now := time.Date(2026, 10, 27, 21, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time {
		v := now.Add(d)
		return &v
	}
	cases := []struct {
		name    string
		snap    worker.WorkerSnapshot
		apiMode bool
		want    bool
	}{
		{"direct mode is always open", worker.WorkerSnapshot{}, false, true},
		{"no platform success yet", worker.WorkerSnapshot{}, true, false},
		{"platform failing", worker.WorkerSnapshot{PlatformOKAt: at(-10 * time.Second), PlatformFailingSince: at(-5 * time.Second)}, true, false},
		{"recent platform success", worker.WorkerSnapshot{PlatformOKAt: at(-30 * time.Second)}, true, true},
		{"platform success too old", worker.WorkerSnapshot{PlatformOKAt: at(-61 * time.Second)}, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := meshPlatformHealthy(tc.snap, tc.apiMode, now); got != tc.want {
				t.Fatalf("meshPlatformHealthy = %t, want %t", got, tc.want)
			}
		})
	}
}
