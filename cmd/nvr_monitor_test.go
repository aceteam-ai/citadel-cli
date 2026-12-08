package cmd

import (
	"reflect"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/nvr"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

// TestNVRHealthShapeParity guards the hand-maintained mirror between
// nvr.Snapshot/CameraHealth (the source of truth the monitor owns) and
// status.NVRHealth/NVRCameraHealth (the heartbeat-facing projection
// nvrHealthFrom builds). internal/status cannot import internal/nvr, so nothing
// but this test keeps the two shapes honest: a field added to one without the
// other would silently never reach the heartbeat. Mirrors TestSwapShapeParity.
func TestNVRHealthShapeParity(t *testing.T) {
	assertFieldsMatch := func(t *testing.T, source, mirror reflect.Type) {
		t.Helper()
		sourceFields := jsonFieldNames(source)
		mirrorFields := jsonFieldNames(mirror)
		for name := range sourceFields {
			if _, ok := mirrorFields[name]; !ok {
				t.Errorf("%s has JSON field %q with no counterpart in %s -- "+
					"a field was added to the nvr monitor's source-of-truth type "+
					"without updating the heartbeat mirror (and nvrHealthFrom), "+
					"so it will never reach the heartbeat", source, name, mirror)
			}
		}
		for name := range mirrorFields {
			if _, ok := sourceFields[name]; !ok {
				t.Errorf("%s has JSON field %q with no counterpart in %s -- "+
					"the heartbeat mirror drifted ahead of its source of truth; "+
					"verify nvrHealthFrom still maps this field", mirror, name, source)
			}
		}
	}

	t.Run("Snapshot/NVRHealth", func(t *testing.T) {
		assertFieldsMatch(t,
			reflect.TypeOf(nvr.Snapshot{}),
			reflect.TypeOf(status.NVRHealth{}))
	})
	t.Run("CameraHealth/NVRCameraHealth", func(t *testing.T) {
		assertFieldsMatch(t,
			reflect.TypeOf(nvr.CameraHealth{}),
			reflect.TypeOf(status.NVRCameraHealth{}))
	})
}

// TestNVRSelfHealGate pins the self-heal gate decision (citadel-cli#1295):
// disabled is always off; a lockfile module entry short-circuits (never probes
// the container); a lockfile miss falls back to the container-exists probe so a
// hand-built / citadel-run NVR with no lockfile entry is still covered.
func TestNVRSelfHealGate(t *testing.T) {
	t.Run("disabled is always off and never probes", func(t *testing.T) {
		probed := false
		if nvrSelfHealGate(false, true, func() bool { probed = true; return true }) {
			t.Error("disabled gate returned true")
		}
		if probed {
			t.Error("bridgeExists probed while self-heal disabled")
		}
	})
	t.Run("module installed short-circuits the probe", func(t *testing.T) {
		probed := false
		if !nvrSelfHealGate(true, true, func() bool { probed = true; return false }) {
			t.Error("module-installed gate returned false")
		}
		if probed {
			t.Error("bridgeExists probed when the module is already in the lockfile")
		}
	})
	t.Run("lockfile miss falls back to container probe", func(t *testing.T) {
		if !nvrSelfHealGate(true, false, func() bool { return true }) {
			t.Error("gate off even though the wyze-bridge container exists")
		}
		if nvrSelfHealGate(true, false, func() bool { return false }) {
			t.Error("gate on with neither a lockfile entry nor a container")
		}
	})
}

// TestNVRHealthFrom pins the nvr.Snapshot -> status.NVRHealth projection,
// including the "omit until the monitor has run" rule (UpdatedAt zero -> nil),
// mirroring reconcileHealthFrom's conditional-nil contract.
func TestNVRHealthFrom(t *testing.T) {
	// Never reconciled: nil so NodeStatus.NVR stays omitted.
	if got := nvrHealthFrom(nvr.Snapshot{}); got != nil {
		t.Errorf("nvrHealthFrom(zero) = %+v, want nil", got)
	}

	now := time.Unix(1000, 0)
	restarted := time.Unix(900, 0)
	stalled := time.Unix(800, 0)
	in := nvr.Snapshot{
		BridgeRunning: true,
		LastRestartAt: restarted,
		LastError:     "boom",
		UpdatedAt:     now,
		Cameras: []nvr.CameraHealth{
			{Name: "front", State: nvr.CameraOffline, FPS: 0, RestartCount: 2, StalledSince: stalled, LastRestartAt: restarted},
			{Name: "side", State: nvr.CameraRecording, FPS: 5.0},
		},
	}
	want := &status.NVRHealth{
		BridgeRunning: true,
		LastRestartAt: restarted,
		LastError:     "boom",
		UpdatedAt:     now,
		Cameras: []status.NVRCameraHealth{
			{Name: "front", State: "offline", FPS: 0, RestartCount: 2, StalledSince: stalled, LastRestartAt: restarted},
			{Name: "side", State: "recording", FPS: 5.0},
		},
	}
	if got := nvrHealthFrom(in); !reflect.DeepEqual(got, want) {
		t.Errorf("nvrHealthFrom() = %+v, want %+v", got, want)
	}
}

// TestResolveNVRSelfHealPrecedence pins the #1299 resolution order: the
// CITADEL_NVR_SELF_HEAL env var wins when set, the persisted nvr.yaml applies
// otherwise, and the #1295 default stays ON when neither wrote a value. The
// "From" core takes configDir explicitly so the test never reads a real
// machine-global node config directory.
func TestResolveNVRSelfHealPrecedence(t *testing.T) {
	dir := t.TempDir()

	if !resolveNVRSelfHealFrom("", dir) {
		t.Fatal("default (no env, no nvr.yaml) must keep self-heal ON (#1295)")
	}

	// Persisted file disables it; env unset means the file wins.
	if err := config.SaveNVR(dir, &config.NVR{SelfHealEnabled: false}); err != nil {
		t.Fatalf("SaveNVR: %v", err)
	}
	if resolveNVRSelfHealFrom("", dir) {
		t.Error("nvr.yaml self_heal_enabled: false was ignored")
	}

	// Env wins over the persisted file, in both directions.
	if !resolveNVRSelfHealFrom("1", dir) {
		t.Error("CITADEL_NVR_SELF_HEAL=1 should override the persisted false")
	}
	if err := config.SaveNVR(dir, &config.NVR{SelfHealEnabled: true}); err != nil {
		t.Fatalf("SaveNVR: %v", err)
	}
	for _, v := range []string{"0", "false", "no", "off", "FALSE"} {
		if resolveNVRSelfHealFrom(v, dir) {
			t.Errorf("CITADEL_NVR_SELF_HEAL=%q should override the persisted true", v)
		}
	}
}

// TestResolveNVRStallThresholdPrecedence pins the #1299 dwell resolution:
// CITADEL_NVR_STALL_SECONDS wins when it parses to a positive integer, then
// nvr.yaml stall_seconds, then the built-in 5m default.
func TestResolveNVRStallThresholdPrecedence(t *testing.T) {
	dir := t.TempDir()

	if got := resolveNVRStallThresholdFrom("", config.LoadNVR(dir)); got != nvr.DefaultStallThreshold {
		t.Errorf("default threshold = %v, want %v", got, nvr.DefaultStallThreshold)
	}

	if got := resolveNVRStallThresholdFrom("", &config.NVR{StallSeconds: 90}); got != 90*time.Second {
		t.Errorf("persisted threshold = %v, want 90s", got)
	}

	// Env wins when set; an invalid/non-positive env value falls through to the
	// persisted value rather than disabling the dwell.
	if got := resolveNVRStallThresholdFrom("30", &config.NVR{StallSeconds: 90}); got != 30*time.Second {
		t.Errorf("env threshold = %v, want 30s", got)
	}
	for _, v := range []string{"0", "-5", "abc"} {
		if got := resolveNVRStallThresholdFrom(v, &config.NVR{StallSeconds: 90}); got != 90*time.Second {
			t.Errorf("env %q should fall back to the persisted 90s, got %v", v, got)
		}
	}
}
