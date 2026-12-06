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
// worker's live network server and returns it. It returns nil, starting
// nothing, when this worker does not hold the single-instance lock (a second
// worker must not redial or reauth the same node) or when there is no global
// server.
func startMeshHealer(ctx context.Context, deviceConfig *DeviceConfig, state *worker.WorkerState, apiMode, lockHeld bool) *network.MeshHealer {
	if !lockHeld {
		Debug("mesh healer disabled (single-instance lock not held)")
		return nil
	}
	server := network.Global()
	if server == nil {
		return nil
	}

	cfg := meshHealerConfig(deviceConfig, state, apiMode, meshHealerKeyMintAllowed(), time.Now)
	cfg.Dir = network.GetNodeConfigDir()
	cfg.Backend = server
	cfg.Logf = func(format string, args ...any) { Log(format, args...) }
	return network.StartMeshHealer(ctx, cfg)
}

// meshHealerKeyMintAllowed applies the key renewer's operator opt-outs
// (--no-key-renew, or a non-positive CITADEL_KEY_RENEW_INTERVAL) to the
// healer's authkey fallback. Redial stays on either way.
func meshHealerKeyMintAllowed() bool {
	if workNoKeyRenew {
		return false
	}
	_, enabled := keyRenewIntervalFromEnv()
	return enabled
}

// meshHealerConfig builds the healer's platform gate and credential fallback.
//
// In API mode the healer may only re-dial or re-auth while the worker's own
// platform API observations are healthy, and the authkey fallback is armed
// only when a device token exists and the operator has not opted out of key
// minting. In direct-Redis mode there is no platform API health to gate on,
// so the gate is open for Redial, and the authkey fallback is off: it would
// call the platform API with nothing showing that API is healthy.
func meshHealerConfig(deviceConfig *DeviceConfig, state *worker.WorkerState, apiMode, allowKeyMint bool, now func() time.Time) network.MeshHealerConfig {
	cfg := network.MeshHealerConfig{
		PlatformHealthy: func(context.Context) bool { return true },
	}
	if !apiMode {
		return cfg
	}
	cfg.PlatformHealthy = func(context.Context) bool {
		if state == nil {
			return false
		}
		return meshPlatformHealthy(state.Snapshot(), apiMode, now())
	}

	if !allowKeyMint || deviceConfig == nil || deviceConfig.DeviceAPIToken == "" {
		return cfg
	}
	token := deviceConfig.DeviceAPIToken
	apiBaseURL := deviceConfig.APIBaseURL
	if apiBaseURL == "" {
		apiBaseURL = authServiceURL
	}
	if apiBaseURL == "" {
		return cfg
	}
	cfg.Reauth = func(fetchCtx context.Context) (string, error) {
		return network.FetchFreshAuthkey(fetchCtx, apiBaseURL, token)
	}
	return cfg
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
