package jobs

import (
	"encoding/json"
	"strings"
	"testing"

	citadelconfig "github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

const perNodeStreamQueue = "jobs:v1:shell:org_test:node:1008"

func runDeviceConfigFromQueue(t *testing.T, h *ConfigHandler, sourceQueue string, cfg map[string]any) string {
	t.Helper()
	payload, _ := json.Marshal(cfg)
	out, err := h.Execute(JobContext{}, &nexus.Job{
		Type:        "APPLY_DEVICE_CONFIG",
		SourceQueue: sourceQueue,
		Payload:     map[string]string{"config": string(payload)},
	})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return string(out)
}

// TestApplyDeviceConfigSharedQueueDropsPermissionGrants: from a shared queue,
// enabling any sensitive surface or setting/clearing the node passcode is
// dropped and named in the result.
func TestApplyDeviceConfigSharedQueueDropsPermissionGrants(t *testing.T) {
	for _, c := range []struct{ key, label string }{
		{"consoleEnabled", "Console"},
		{"desktopEnabled", "Desktop"},
		{"filesEnabled", "Files"},
		{"shellEnabled", "Shell"},
	} {
		t.Run(c.key, func(t *testing.T) {
			h, dir := postureHandler(t, citadelconfig.DefaultPermissions())
			out := runDeviceConfigFromQueue(t, h, "jobs:v1:shell:org_test", map[string]any{c.key: true})
			if !strings.Contains(out, "Dropped "+c.key) || !strings.Contains(out, c.label) {
				t.Fatalf("no drop line for %s: %q", c.key, out)
			}
			p, err := citadelconfig.LoadPermissionsStrict(dir)
			if err != nil {
				t.Fatal(err)
			}
			if p.Console || p.Desktop || p.Files || p.Shell {
				t.Fatalf("%s=true from a shared queue was applied: %+v", c.key, p)
			}
		})
	}
	t.Run("passcode set", func(t *testing.T) {
		h, dir := postureHandler(t, citadelconfig.DefaultPermissions())
		out := runDeviceConfigFromQueue(t, h, "jobs:v1:shell:org_test", map[string]any{"nodePasscode": "2468"})
		if !strings.Contains(out, "Dropped nodePasscode") {
			t.Fatalf("no drop line for nodePasscode: %q", out)
		}
		if p, _ := citadelconfig.LoadPermissionsStrict(dir); p.HasPasscode() {
			t.Fatal("a passcode set from a shared queue was applied")
		}
	})
	t.Run("passcode clear", func(t *testing.T) {
		base := citadelconfig.DefaultPermissions()
		if err := base.SetPasscode("2468"); err != nil {
			t.Fatal(err)
		}
		h, dir := postureHandler(t, base)
		out := runDeviceConfigFromQueue(t, h, "jobs:v1:shell:org_test", map[string]any{"nodePasscode": ""})
		if !strings.Contains(out, "Dropped nodePasscode") {
			t.Fatalf("no drop line for nodePasscode clear: %q", out)
		}
		if p, _ := citadelconfig.LoadPermissionsStrict(dir); !p.VerifyPasscode("2468") {
			t.Fatal("a passcode clear from a shared queue was applied")
		}
	})
}

// TestApplyDeviceConfigPerNodeStreamAppliesPermissionGrants: the same job on
// this node's own stream applies, including a passcode clear.
func TestApplyDeviceConfigPerNodeStreamAppliesPermissionGrants(t *testing.T) {
	h, dir := postureHandler(t, citadelconfig.DefaultPermissions())
	out := runDeviceConfigFromQueue(t, h, perNodeStreamQueue, map[string]any{
		"consoleEnabled": true, "desktopEnabled": true, "filesEnabled": true,
		"shellEnabled": true, "nodePasscode": "2468",
	})
	if strings.Contains(out, "Dropped") {
		t.Fatalf("per-node stream fields were dropped: %q", out)
	}
	p, err := citadelconfig.LoadPermissionsStrict(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Console || !p.Desktop || !p.Files || !p.Shell || !p.VerifyPasscode("2468") {
		t.Fatalf("per-node stream grants were not applied: %+v", p)
	}

	out = runDeviceConfigFromQueue(t, h, perNodeStreamQueue, map[string]any{"nodePasscode": ""})
	if strings.Contains(out, "Dropped") {
		t.Fatalf("per-node passcode clear was dropped: %q", out)
	}
	if p, _ := citadelconfig.LoadPermissionsStrict(dir); p.HasPasscode() {
		t.Fatal("per-node passcode clear was not applied")
	}
}

// TestApplyDeviceConfigSharedQueueAppliesDisable: revocation is never blocked
// by the transport, so turning a surface off from a shared queue still applies.
func TestApplyDeviceConfigSharedQueueAppliesDisable(t *testing.T) {
	base := citadelconfig.DefaultPermissions()
	base.Console, base.Desktop, base.Files, base.Shell = true, true, true, true
	h, dir := postureHandler(t, base)
	out := runDeviceConfigFromQueue(t, h, "jobs:v1:shell:org_test", map[string]any{
		"consoleEnabled": false, "desktopEnabled": false, "filesEnabled": false, "shellEnabled": false,
	})
	if strings.Contains(out, "Dropped") {
		t.Fatalf("a disable from a shared queue was dropped: %q", out)
	}
	p, err := citadelconfig.LoadPermissionsStrict(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p.Console || p.Desktop || p.Files || p.Shell {
		t.Fatalf("a disable from a shared queue was not applied: %+v", p)
	}
}
