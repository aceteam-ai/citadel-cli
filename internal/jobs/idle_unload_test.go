package jobs

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestUpdateManifest_PreservesIdleUnloadAfter is the citadel-cli#2884
// field-drop guard: APPLY_DEVICE_CONFIG rewrites the whole citadel.yaml
// through ManifestService, and serviceStart reads it through manifestService.
func TestUpdateManifest_PreservesIdleUnloadAfter(t *testing.T) {
	dir := t.TempDir()
	path := writeMemLimitManifest(t, dir, "node:\n  name: existing-node\nservices:\n  - name: llamacpp\n    compose_file: ./services/llamacpp.yml\n    idle_unload_after: 15m\n")
	if err := NewConfigHandler(dir).updateManifest(dir, &DeviceConfig{DeviceName: "existing-node"}); err != nil {
		t.Fatalf("updateManifest: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got CitadelManifest
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Services[0].IdleUnloadAfter != "15m" {
		t.Fatalf("idle_unload_after dropped by APPLY_DEVICE_CONFIG:\n%s", data)
	}
	var m struct {
		Services []manifestService `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	if m.Services[0].IdleUnloadAfter != "15m" {
		t.Fatalf("manifestService idle_unload_after = %+v", m.Services)
	}
}
