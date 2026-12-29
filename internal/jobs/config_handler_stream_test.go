package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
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
		{"browserEnabled", "Browser"},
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
			if p.Console || p.Desktop || p.Browser || p.Files || p.Shell {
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
		"consoleEnabled": true, "desktopEnabled": true, "browserEnabled": true, "filesEnabled": true,
		"shellEnabled": true, "nodePasscode": "2468",
	})
	if strings.Contains(out, "Dropped") {
		t.Fatalf("per-node stream fields were dropped: %q", out)
	}
	p, err := citadelconfig.LoadPermissionsStrict(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Console || !p.Desktop || !p.Browser || !p.Files || !p.Shell || !p.VerifyPasscode("2468") {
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
	base.Console, base.Desktop, base.Browser, base.Files, base.Shell = true, true, true, true, true
	h, dir := postureHandler(t, base)
	out := runDeviceConfigFromQueue(t, h, "jobs:v1:shell:org_test", map[string]any{
		"consoleEnabled": false, "desktopEnabled": false, "browserEnabled": false, "filesEnabled": false, "shellEnabled": false,
	})
	if strings.Contains(out, "Dropped") {
		t.Fatalf("a disable from a shared queue was dropped: %q", out)
	}
	p, err := citadelconfig.LoadPermissionsStrict(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p.Console || p.Desktop || p.Browser || p.Files || p.Shell {
		t.Fatalf("a disable from a shared queue was not applied: %+v", p)
	}
}

// hostGrantCases are the turn-ons beyond the four surfaces that the setup
// posture also refuses: each must be dropped from a shared queue.
var hostGrantCases = []struct {
	key     string
	cfg     DeviceConfig
	dropped func(DeviceConfig) bool
}{
	{"egressRelay", DeviceConfig{EgressRelay: boolPtr(true)}, func(c DeviceConfig) bool { return c.EgressRelay == nil }},
	{"egressAllowLan", DeviceConfig{EgressAllowLan: boolPtr(true)}, func(c DeviceConfig) bool { return c.EgressAllowLan == nil }},
	{"vncEnabled", DeviceConfig{VNCEnabled: true, VNCPassword: "chosen"}, func(c DeviceConfig) bool { return !c.VNCEnabled && c.VNCPassword == "" }},
	{"services", DeviceConfig{Services: []string{"ollama"}}, func(c DeviceConfig) bool { return len(c.Services) == 0 && !c.AutoStartServices }},
	{"services", DeviceConfig{AutoStartServices: true}, func(c DeviceConfig) bool { return !c.AutoStartServices }},
}

func boolPtr(b bool) *bool { return &b }

// TestDeviceConfigStreamFilterHostGrants: VNC with its password, the egress
// relay and its LAN destinations, and services are dropped from a shared queue
// and kept on this node's own stream.
func TestDeviceConfigStreamFilterHostGrants(t *testing.T) {
	for _, c := range hostGrantCases {
		t.Run(c.key+"/shared", func(t *testing.T) {
			cfg := c.cfg
			out := applyDeviceConfigStreamFilter("jobs:v1:shell:org_test", &cfg)
			if !strings.Contains(out, "Dropped "+c.key) {
				t.Fatalf("no drop line for %s: %q", c.key, out)
			}
			if !c.dropped(cfg) {
				t.Fatalf("%s survived a shared queue: %+v", c.key, cfg)
			}
		})
		t.Run(c.key+"/per-node", func(t *testing.T) {
			cfg := c.cfg
			if out := applyDeviceConfigStreamFilter(perNodeStreamQueue, &cfg); out != "" {
				t.Fatalf("per-node %s was dropped: %q", c.key, out)
			}
			if c.dropped(cfg) {
				t.Fatalf("per-node %s was cleared: %+v", c.key, cfg)
			}
		})
	}
	t.Run("turn-off kept from a shared queue", func(t *testing.T) {
		cfg := DeviceConfig{EgressRelay: boolPtr(false), EgressAllowLan: boolPtr(false)}
		if out := applyDeviceConfigStreamFilter("jobs:v1:shell:org_test", &cfg); out != "" {
			t.Fatalf("a turn-off was dropped: %q", out)
		}
		if cfg.EgressRelay == nil || *cfg.EgressRelay || cfg.EgressAllowLan == nil || *cfg.EgressAllowLan {
			t.Fatalf("a turn-off was changed: %+v", cfg)
		}
	})
}

// TestApplyDeviceConfigSharedQueueDropsHostGrants: end to end through
// Execute, a shared-queue job asking for VNC, the relay with LAN, and a
// started service applies none of them and names each in the result.
func TestApplyDeviceConfigSharedQueueDropsHostGrants(t *testing.T) {
	h, dir := postureHandler(t, citadelconfig.DefaultPermissions())
	out := runDeviceConfigFromQueue(t, h, "jobs:v1:shell:org_test", map[string]any{
		"deviceName": "pc", "vncEnabled": true, "vncPassword": "chosen",
		"egressRelay": true, "egressAllowLan": true,
		"services": []string{"ollama"}, "autoStartServices": true,
	})
	for _, key := range []string{"vncEnabled", "egressRelay", "egressAllowLan", "services"} {
		if !strings.Contains(out, "Dropped "+key) {
			t.Errorf("no drop line for %s: %q", key, out)
		}
	}
	for _, applied := range []string{"VNC server enabled", "Egress relay", "Started"} {
		if strings.Contains(out, applied) {
			t.Errorf("%q was applied from a shared queue: %q", applied, out)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "citadel.yaml")); strings.Contains(string(b), "ollama") {
		t.Errorf("a service was added to the manifest from a shared queue:\n%s", b)
	}
}
