// cmd/status_mesh.go
// Marker-derived mesh control-plane reporting for `citadel status`
// (citadel-cli#1497). The status process must not ask its own backend: that
// can reconnect successfully and print ONLINE while the long-running worker's
// control/map session is stuck.
package cmd

import (
	"fmt"
	"io"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
)

// meshControlSnapshot reads the worker marker and classifies it at now.
func meshControlSnapshot(dir string, now time.Time) (network.MeshControlState, *network.MeshSessionMarker) {
	marker := network.LoadMeshSessionMarker(dir)
	return network.MeshControlStateFor(marker, now), marker
}

// printMeshControlPlane renders the worker's real control-session state.
func printMeshControlPlane(w io.Writer, dir string, now time.Time) {
	state, marker := meshControlSnapshot(dir, now)

	switch state {
	case network.MeshControlConnected:
		lastMapUpdate := time.Time{}
		if marker != nil {
			lastMapUpdate = marker.LastMapUpdateAt
		}
		fmt.Fprintf(w, "  %s:\t%s\n", labelColor.Sprint("Control plane"),
			goodColor.Sprintf("🟢 connected (last map update %s)", meshMarkerAge(now, lastMapUpdate)))
	case network.MeshControlStale:
		detail := "no recent map update"
		if marker != nil && !marker.UnhealthyFrom.IsZero() {
			detail = "unhealthy for " + meshMarkerAge(now, marker.UnhealthyFrom)
		} else if marker != nil && !marker.LastMapUpdateAt.IsZero() {
			detail = "last map update " + meshMarkerAge(now, marker.LastMapUpdateAt) + " ago"
		}
		fmt.Fprintf(w, "  %s:\t%s\n", labelColor.Sprint("Control plane"),
			warnColor.Sprintf("🟡 STALE (%s)", detail))
	default:
		detail := "no live worker"
		if marker != nil && marker.StatusUnavailable && !marker.LastCheckAt.IsZero() {
			detail = "mesh status unavailable (worker last checked " + meshMarkerAge(now, marker.LastCheckAt) + " ago)"
		} else if marker != nil && !marker.LastCheckAt.IsZero() {
			detail = "worker last checked " + meshMarkerAge(now, marker.LastCheckAt) + " ago"
		}
		fmt.Fprintf(w, "  %s:\t%s\n", labelColor.Sprint("Control plane"),
			faintColor.Sprintf("⚪ unknown (%s)", detail))
	}
}

// meshMarkerAge renders a duration without depending on wall-clock precision,
// so status output stays stable across a one-second sampling jitter.
func meshMarkerAge(now, then time.Time) string {
	if then.IsZero() {
		return "never"
	}
	age := now.Sub(then)
	if age < 0 {
		age = 0
	}
	if age < time.Second {
		return "just now"
	}
	return age.Round(time.Second).String()
}
