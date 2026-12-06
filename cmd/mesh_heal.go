// cmd/mesh_heal.go
// Wires the mesh-session healer into the long-running worker (issue #1497).
package cmd

import (
	"context"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// startMeshHealer starts the background control/map-session healer for the
// worker's live network server. It no-ops when there is no global server.
//
// Platform health is taken from the worker's own API observations: the healer
// may only re-dial or re-auth while the platform API is actually healthy. In
// direct-Redis mode there is no platform API to gate on, so the gate is open.
func startMeshHealer(ctx context.Context, deviceConfig *DeviceConfig, state *worker.WorkerState, apiMode bool) {
	server := network.Global()
	if server == nil {
		return
	}

	apiBaseURL, token := "", ""
	if deviceConfig != nil {
		apiBaseURL = deviceConfig.APIBaseURL
		token = deviceConfig.DeviceAPIToken
	}
	if apiBaseURL == "" {
		apiBaseURL = authServiceURL
	}

	var reauth func(context.Context) (string, error)
	if token != "" && apiBaseURL != "" {
		reauth = func(fetchCtx context.Context) (string, error) {
			return network.FetchFreshAuthkey(fetchCtx, apiBaseURL, token)
		}
	}

	platformHealthy := func(context.Context) bool { return true }
	if apiMode {
		platformHealthy = func(context.Context) bool {
			if state == nil {
				return false
			}
			return meshPlatformHealthy(state.Snapshot(), apiMode, time.Now())
		}
	}

	network.StartMeshHealer(ctx, network.MeshHealerConfig{
		Dir:             network.GetNodeConfigDir(),
		Backend:         server,
		PlatformHealthy: platformHealthy,
		Reauth:          reauth,
		Logf:            func(format string, args ...any) { Log(format, args...) },
	})
}

// meshPlatformHealthy is the healer's platform gate. In direct-Redis mode
// there is no platform API to gate on, so it is open. In API mode the worker
// must have a recent successful platform call (within two check intervals)
// and no ongoing failure streak.
func meshPlatformHealthy(snap worker.WorkerSnapshot, apiMode bool, now time.Time) bool {
	if !apiMode {
		return true
	}
	if snap.PlatformOKAt == nil || snap.PlatformFailingSince != nil {
		return false
	}
	return now.Sub(*snap.PlatformOKAt) <= 2*network.MeshHealCheckInterval
}
