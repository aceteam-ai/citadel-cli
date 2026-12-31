package jobs

import (
	"strings"
	"testing"

	citadelconfig "github.com/aceteam-ai/citadel-cli/internal/config"
)

// TestApplyDeviceConfigCannotGrantShareCompute (citadel-cli#1932): no remote
// APPLY_DEVICE_CONFIG spelling turns compute sharing on, on a setup-page PC
// or a fleet node, and a remote change to another surface keeps a grant the
// human made at the PC.
func TestApplyDeviceConfigCannotGrantShareCompute(t *testing.T) {
	attempt := map[string]any{
		"deviceName": "pc", "shareCompute": true, "share_compute": true, "computeEnabled": true,
		"shareComputeEnabled": true, "permissions": map[string]any{"share_compute": true, "shareCompute": true},
	}
	for name, base := range map[string]*citadelconfig.Permissions{
		"posture": setupPosturePerms(),
		"fleet":   citadelconfig.DefaultPermissions(),
	} {
		t.Run(name, func(t *testing.T) {
			h, dir := postureHandler(t, base)
			runDeviceConfig(t, h, attempt)
			// A request that does save permissions must not carry it in either.
			runDeviceConfig(t, h, map[string]any{"deviceName": "pc", "filesEnabled": false, "shareCompute": true})
			p, err := citadelconfig.LoadPermissionsStrict(dir)
			if err != nil {
				t.Fatal(err)
			}
			if p.ShareCompute {
				t.Fatalf("a remote request granted compute sharing: %+v", p)
			}
		})
	}
	t.Run("a human grant survives a remote change", func(t *testing.T) {
		base := setupPosturePerms()
		base.Files, base.ShareCompute = true, true
		h, dir := postureHandler(t, base)
		out := runDeviceConfig(t, h, map[string]any{"deviceName": "pc", "filesEnabled": false})
		if strings.Contains(out, "Refused") {
			t.Fatalf("turning files off was refused: %q", out)
		}
		p, _ := citadelconfig.LoadPermissionsStrict(dir)
		if p.Files || !p.ShareCompute || p.SetupPosture == "" {
			t.Fatalf("a remote change dropped the human's compute grant: %+v", p)
		}
	})
}
