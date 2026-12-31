package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	citadelconfig "github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

func applyExpiringConfig(t *testing.T, dir, queue string, payload map[string]any) (string, error) {
	t.Helper()
	h := NewConfigHandler(dir)
	h.PermissionsDir = dir
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	result, err := h.Execute(JobContext{}, &nexus.Job{Type: "APPLY_DEVICE_CONFIG", SourceQueue: queue, Payload: map[string]string{"config": string(data)}})
	return string(result), err
}

func TestApplyDeviceConfigPermissionExpiry(t *testing.T) {
	dir := t.TempDir()
	deadline := time.Now().Add(2 * time.Minute).UTC().Truncate(time.Second)
	changes := map[string]any{"browserEnabled": true, "desktopEnabled": true, "filesEnabled": true, "consoleEnabled": true, "shellEnabled": true}
	expiries := map[string]string{}
	for _, surface := range []string{"browser", "desktop", "files", "console", "shell"} {
		expiries[surface] = deadline.Format(time.RFC3339)
	}
	changes["expiresAt"] = expiries
	result, err := applyExpiringConfig(t, dir, perNodeStreamQueue, changes)
	if err != nil || strings.Contains(result, "Warning:") {
		t.Fatalf("apply: %s %v", result, err)
	}
	p := citadelconfig.LoadPermissions(dir)
	if !p.Browser || !p.Desktop || !p.Files || !p.Console || !p.Shell {
		t.Fatal("unexpired flags not enabled")
	}
	for surface := range expiries {
		if !p.ExpiresAt[surface].Equal(deadline) {
			t.Fatalf("%s deadline not persisted", surface)
		}
	}
	// An unrelated update must preserve every deadline.
	if _, err := applyExpiringConfig(t, dir, perNodeStreamQueue, map[string]any{"deviceName": "node"}); err != nil {
		t.Fatal(err)
	}
	if len(citadelconfig.LoadPermissions(dir).ExpiresAt) != len(expiries) {
		t.Fatal("omitted grants changed")
	}
	// Re-enable with a new deadline, then re-enable permanently.
	newDeadline := deadline.Add(7 * 24 * time.Hour)
	if _, err := applyExpiringConfig(t, dir, perNodeStreamQueue, map[string]any{"shellEnabled": true, "expiresAt": map[string]string{"shell": newDeadline.Format(time.RFC3339)}}); err != nil {
		t.Fatal(err)
	}
	if !citadelconfig.LoadPermissions(dir).ExpiresAt["shell"].Equal(newDeadline) {
		t.Fatal("deadline was not replaced")
	}
	if _, err := applyExpiringConfig(t, dir, perNodeStreamQueue, map[string]any{"shellEnabled": true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := citadelconfig.LoadPermissions(dir).ExpiresAt["shell"]; ok {
		t.Fatal("permanent re-enable kept old deadline")
	}
	// Disable always wins, including against a malformed unused deadline.
	if _, err := applyExpiringConfig(t, dir, perNodeStreamQueue, map[string]any{"filesEnabled": false, "expiresAt": map[string]string{"files": "invalid"}}); err != nil {
		t.Fatal(err)
	}
	p = citadelconfig.LoadPermissions(dir)
	if p.Files {
		t.Fatal("disable ignored")
	}
	if _, ok := p.ExpiresAt["files"]; ok {
		t.Fatal("disable kept deadline")
	}
}

func TestApplyDeviceConfigExpiryCannotBypassGrantFilters(t *testing.T) {
	for _, posture := range []bool{false, true} {
		dir := t.TempDir()
		p := citadelconfig.DefaultPermissions()
		if posture {
			p.SetupPosture = citadelconfig.SetupPostureCobrowseOnly
		}
		if err := citadelconfig.SavePermissions(dir, p); err != nil {
			t.Fatal(err)
		}
		queue := "jobs:v1:shell:shared"
		if posture {
			queue = perNodeStreamQueue
		}
		changes := map[string]any{"shellEnabled": true, "browserEnabled": true, "expiresAt": map[string]string{"shell": time.Now().Add(time.Hour).Format(time.RFC3339), "browser": time.Now().Add(time.Hour).Format(time.RFC3339)}}
		if _, err := applyExpiringConfig(t, dir, queue, changes); err != nil {
			t.Fatal(err)
		}
		p = citadelconfig.LoadPermissions(dir)
		if p.Shell || p.Browser || len(p.ExpiresAt) > 0 {
			t.Fatalf("expiry bypassed grant filter (posture=%v)", posture)
		}
	}
}

func TestApplyDeviceConfigInvalidExpiryHasNoEffects(t *testing.T) {
	for _, changes := range []map[string]any{
		{"shellEnabled": true, "expiresAt": map[string]string{"shell": "tomorrow"}},
		{"shellEnabled": true, "expiresAt": map[string]string{"shell": "0001-01-01T00:00:00Z"}},
		{"expiresAt": map[string]string{"shell": "2030-01-01T00:00:00Z"}},
		{"shellEnabled": true, "expiresAt": map[string]string{"unknown": "2030-01-01T00:00:00Z"}},
	} {
		dir := t.TempDir()
		if _, err := applyExpiringConfig(t, dir, perNodeStreamQueue, changes); err == nil {
			t.Fatalf("invalid request accepted: %v", changes)
		}
		if _, err := os.Stat(filepath.Join(dir, "citadel.yaml")); !os.IsNotExist(err) {
			t.Fatal("invalid request had manifest effects")
		}
		if citadelconfig.LoadPermissions(dir).Shell {
			t.Fatal("invalid expiry enabled shell")
		}
	}
}

func TestApplyDeviceConfigContainerExpiryPreservesLocalOnlyEnable(t *testing.T) {
	dir := t.TempDir()
	deadline := time.Now().Add(time.Hour)
	p := citadelconfig.DefaultPermissions()
	if err := p.SetSurface("container_host", true, &deadline); err != nil {
		t.Fatal(err)
	}
	if err := citadelconfig.SavePermissions(dir, p); err != nil {
		t.Fatal(err)
	}
	if _, err := applyExpiringConfig(t, dir, perNodeStreamQueue, map[string]any{"containerHostEnabled": true, "expiresAt": map[string]string{"container_host": deadline.Format(time.RFC3339)}}); err == nil {
		t.Fatal("remote container enable allowed")
	}
	if _, err := applyExpiringConfig(t, dir, perNodeStreamQueue, map[string]any{"containerHostEnabled": false}); err != nil {
		t.Fatal(err)
	}
	p = citadelconfig.LoadPermissions(dir)
	if p.ContainerHost || len(p.ExpiresAt) != 0 {
		t.Fatal("container disable did not clear expiry")
	}
}
