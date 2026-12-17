package jobs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	citadelconfig "github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// TestStartServices_DockerCLIMissing_RefusesWithFriendlyMessage covers the
// onboarding autostart path (citadel #767 follow-up): APPLY_DEVICE_CONFIG's
// startServices is the fresh-node first-start path (citadel init -> wizard ->
// autoStartServices), the exact scenario the issue reports. With no docker on
// PATH, it must refuse with the friendly platform.PreflightDockerStart
// diagnosis -- never a raw `exec: "docker": executable file not found in
// $PATH` string -- and must refuse before ever touching a compose file (no
// service dirs exist here, so any attempt to exec compose would fail
// differently, proving the preflight is what's stopping this).
func TestStartServices_DockerCLIMissing_RefusesWithFriendlyMessage(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no docker, no native binaries

	h := NewConfigHandler(t.TempDir())
	err := h.startServices(h.ConfigDir, []string{"ollama"})
	if err == nil {
		t.Fatalf("expected startServices to refuse with docker missing from PATH")
	}
	if !strings.Contains(err.Error(), "docker CLI not found on PATH") {
		t.Fatalf("expected friendly docker-missing diagnosis, got: %v", err)
	}
	if strings.Contains(err.Error(), "exec:") {
		t.Fatalf("error must not leak the raw exec error, got: %v", err)
	}
}

// TestDeviceConfig_MeetingEnabledUnmarshal verifies the *bool distinguishes an
// absent field (nil -> leave the persisted toggle untouched) from an explicit
// false (opt out). A plain bool would collapse both to false and silently opt
// every node out whenever any device config is applied.
func TestDeviceConfig_MeetingEnabledUnmarshal(t *testing.T) {
	t.Run("absent -> nil", func(t *testing.T) {
		var c DeviceConfig
		if err := json.Unmarshal([]byte(`{"deviceName":"n"}`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if c.MeetingEnabled != nil {
			t.Errorf("absent meetingEnabled should be nil, got %v", *c.MeetingEnabled)
		}
	})

	t.Run("explicit false -> non-nil false", func(t *testing.T) {
		var c DeviceConfig
		if err := json.Unmarshal([]byte(`{"meetingEnabled":false}`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if c.MeetingEnabled == nil {
			t.Fatal("explicit meetingEnabled:false should be non-nil")
		}
		if *c.MeetingEnabled {
			t.Errorf("explicit meetingEnabled:false should be false, got true")
		}
	})

	t.Run("explicit true -> non-nil true", func(t *testing.T) {
		var c DeviceConfig
		if err := json.Unmarshal([]byte(`{"meetingEnabled":true}`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if c.MeetingEnabled == nil || !*c.MeetingEnabled {
			t.Errorf("explicit meetingEnabled:true should be non-nil true, got %v", c.MeetingEnabled)
		}
	})
}

// TestDeviceConfig_AudioBackupUnmarshal verifies the audio-backup + retention
// fields carry the same absent(nil)-vs-explicit pointer semantics, so applying
// a device config that omits them leaves the persisted values untouched.
func TestDeviceConfig_AudioBackupUnmarshal(t *testing.T) {
	t.Run("absent -> nil", func(t *testing.T) {
		var c DeviceConfig
		if err := json.Unmarshal([]byte(`{"deviceName":"n"}`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if c.AudioBackupEnabled != nil {
			t.Errorf("absent audioBackupEnabled should be nil, got %v", *c.AudioBackupEnabled)
		}
		if c.MeetingRetentionDays != nil {
			t.Errorf("absent meetingRetentionDays should be nil, got %v", *c.MeetingRetentionDays)
		}
	})

	t.Run("explicit values", func(t *testing.T) {
		var c DeviceConfig
		if err := json.Unmarshal([]byte(`{"audioBackupEnabled":false,"meetingRetentionDays":7}`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if c.AudioBackupEnabled == nil || *c.AudioBackupEnabled {
			t.Errorf("audioBackupEnabled:false should be non-nil false, got %v", c.AudioBackupEnabled)
		}
		if c.MeetingRetentionDays == nil || *c.MeetingRetentionDays != 7 {
			t.Errorf("meetingRetentionDays:7 should be non-nil 7, got %v", c.MeetingRetentionDays)
		}
	})
}

// TestUpdateManifest_PreservesPinnedServices pins the fix for citadel#850:
// CitadelManifest here (the round-trip type updateManifest unmarshals the
// whole citadel.yaml into and marshals back out) previously had no
// PinnedServices field, unlike cmd/manifest.go's CitadelManifest -- so ANY
// node's `pinned_services:` allowlist was silently DROPPED the next time
// APPLY_DEVICE_CONFIG ran (dashboard/onboarding config save), un-pinning a
// service and making it preemptible (breaking #577 preemption / #832
// reservations). A device config that doesn't mention pins at all -- the
// normal onboarding-wizard shape -- must leave the existing pins untouched,
// per this struct's own doc contract.
func TestUpdateManifest_PreservesPinnedServices(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")

	initial := `node:
  name: existing-node
  tags: [gpu]
pinned_services:
  - bonsai
  - vllm
services:
  - name: bonsai
    compose_file: ./services/bonsai.yml
`
	if err := os.WriteFile(manifestPath, []byte(initial), 0600); err != nil {
		t.Fatalf("seed manifest: %v", err)
	}

	h := NewConfigHandler(dir)
	// A device config that does not mention pinned_services at all -- the
	// shape APPLY_DEVICE_CONFIG normally receives from the onboarding wizard.
	config := &DeviceConfig{DeviceName: "existing-node"}
	if err := h.updateManifest(dir, config); err != nil {
		t.Fatalf("updateManifest: %v", err)
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}

	var got CitadelManifest
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal round-tripped manifest: %v", err)
	}

	want := []string{"bonsai", "vllm"}
	if !reflect.DeepEqual(got.PinnedServices, want) {
		t.Fatalf("pinned_services did not survive the APPLY_DEVICE_CONFIG round-trip: got %v, want %v", got.PinnedServices, want)
	}

	// Also assert the raw YAML still carries the key, in case a future zero-value
	// change to the field type silently produces a DeepEqual-but-omitted encode.
	if !strings.Contains(string(data), "pinned_services:") {
		t.Fatalf("round-tripped manifest is missing the pinned_services key entirely:\n%s", data)
	}
}

// TestUpdateManifest_PreservesServiceBind pins the aceteam-ai/citadel-cli#1060
// half of the same field-drop failure mode as PinnedServices above: the
// per-service `bind:` escape hatch (#1023) must round-trip through
// APPLY_DEVICE_CONFIG. Before ManifestService gained a Bind field, an operator's
// `bind: all` opt-in was silently DROPPED on every device-config save, dropping
// the engine back to the compose loopback default.
func TestUpdateManifest_PreservesServiceBind(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")

	initial := `node:
  name: existing-node
  tags: [gpu]
services:
  - name: vllm
    compose_file: ./services/vllm.yml
    bind: all
`
	if err := os.WriteFile(manifestPath, []byte(initial), 0600); err != nil {
		t.Fatalf("seed manifest: %v", err)
	}

	h := NewConfigHandler(dir)
	// A device config that does not mention services at all -- the normal
	// onboarding-wizard shape -- must leave the existing bind: opt-in untouched.
	config := &DeviceConfig{DeviceName: "existing-node"}
	if err := h.updateManifest(dir, config); err != nil {
		t.Fatalf("updateManifest: %v", err)
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}

	var got CitadelManifest
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal round-tripped manifest: %v", err)
	}
	var bind string
	for _, s := range got.Services {
		if s.Name == "vllm" {
			bind = s.Bind
		}
	}
	if bind != "all" {
		t.Fatalf("service bind did not survive the APPLY_DEVICE_CONFIG round-trip: got %q, want %q", bind, "all")
	}
	if !strings.Contains(string(data), "bind: all") {
		t.Fatalf("round-tripped manifest is missing the bind: all key entirely:\n%s", data)
	}
}

// TestUpdateManifest_PreservesOllamaMaxLoadedModels is the aceteam-ai/citadel-cli#1209
// field-drop regression guard, identical in shape to PreservesServiceBind above:
// the per-service ollama_max_loaded_models: policy must round-trip through
// APPLY_DEVICE_CONFIG. If ManifestService were missing the OllamaMaxLoadedModels
// field, an operator's one-resident-model policy would be silently DROPPED on
// every dashboard config save, un-capping residency on a memory-tight node.
func TestUpdateManifest_PreservesOllamaMaxLoadedModels(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")

	initial := `node:
  name: existing-node
  tags: [gpu]
services:
  - name: ollama
    compose_file: ./services/ollama.yml
    ollama_max_loaded_models: 1
`
	if err := os.WriteFile(manifestPath, []byte(initial), 0600); err != nil {
		t.Fatalf("seed manifest: %v", err)
	}

	h := NewConfigHandler(dir)
	// A device config that does not mention services at all -- the normal
	// onboarding-wizard shape -- must leave the existing policy untouched.
	config := &DeviceConfig{DeviceName: "existing-node"}
	if err := h.updateManifest(dir, config); err != nil {
		t.Fatalf("updateManifest: %v", err)
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}

	var got CitadelManifest
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal round-tripped manifest: %v", err)
	}
	var policy *int
	for _, s := range got.Services {
		if s.Name == "ollama" {
			policy = s.OllamaMaxLoadedModels
		}
	}
	if policy == nil || *policy != 1 {
		t.Fatalf("ollama_max_loaded_models did not survive the APPLY_DEVICE_CONFIG round-trip: got %v, want 1", policy)
	}
	if !strings.Contains(string(data), "ollama_max_loaded_models: 1") {
		t.Fatalf("round-tripped manifest is missing the ollama_max_loaded_models key entirely:\n%s", data)
	}
}

// TestManifestServiceBindFromFile pins the shared best-effort helper the two
// secondary embedded-engine start paths (llamacpp_inference.go's model-swap
// restart, config_handler.go's APPLY_DEVICE_CONFIG compose-up) use to thread an
// operator's #1023 bind opt-in into CITADEL_<SVC>_BIND, plus the bindEnvForService
// flattening. A "" bind / missing service / unreadable file must fall through to
// nothing injected (the compose ${...:-127.0.0.1} loopback default then wins).
func TestManifestServiceBindFromFile(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")
	manifest := `node:
  name: n
services:
  - name: vllm
    compose_file: ./services/vllm.yml
    bind: all
  - name: llamacpp
    compose_file: ./services/llamacpp.yml
`
	if err := os.WriteFile(manifestPath, []byte(manifest), 0600); err != nil {
		t.Fatalf("seed manifest: %v", err)
	}

	if got := manifestServiceBindFromFile(manifestPath, "vllm"); got != "all" {
		t.Errorf("bind for vllm = %q, want %q", got, "all")
	}
	if got := manifestServiceBindFromFile(manifestPath, "llamacpp"); got != "" {
		t.Errorf("bind for llamacpp (unset) = %q, want \"\"", got)
	}
	if got := manifestServiceBindFromFile(manifestPath, "absent"); got != "" {
		t.Errorf("bind for absent service = %q, want \"\"", got)
	}
	if got := manifestServiceBindFromFile(filepath.Join(dir, "nope.yaml"), "vllm"); got != "" {
		t.Errorf("bind from missing file = %q, want \"\"", got)
	}

	// bindEnvForService: set -> the injected entry; unset -> nil; unrecognized
	// (typo) -> nil (best-effort: compose default wins, not a start failure);
	// non-hatch service -> nil.
	if got := bindEnvForService("vllm", "all"); len(got) != 1 || got[0] != services.EnvVLLMBind+"=0.0.0.0" {
		t.Errorf("bindEnvForService(vllm, all) = %v, want [%s=0.0.0.0]", got, services.EnvVLLMBind)
	}
	if got := bindEnvForService("vllm", ""); got != nil {
		t.Errorf("bindEnvForService(vllm, \"\") = %v, want nil", got)
	}
	if got := bindEnvForService("vllm", "bogus"); got != nil {
		t.Errorf("bindEnvForService(vllm, bogus) = %v, want nil (best-effort skip)", got)
	}
	if got := bindEnvForService("kokoro", "all"); got != nil {
		t.Errorf("bindEnvForService(kokoro, all) = %v, want nil (no hatch)", got)
	}
}

// TestDeviceConfig_EgressRelayUnmarshal pins the same absent(nil)-vs-explicit
// pointer contract as MeetingEnabled/EnergySampling: an omitted field must
// decode to nil (leave the persisted toggle untouched), never to a
// zero-value false that would silently disable the relay on every
// unrelated device-config push.
func TestDeviceConfig_EgressRelayUnmarshal(t *testing.T) {
	t.Run("absent -> nil", func(t *testing.T) {
		var c DeviceConfig
		if err := json.Unmarshal([]byte(`{"deviceName":"n"}`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if c.EgressRelay != nil {
			t.Errorf("absent egressRelay should be nil, got %v", *c.EgressRelay)
		}
		if c.EgressAllowLan != nil {
			t.Errorf("absent egressAllowLan should be nil, got %v", *c.EgressAllowLan)
		}
	})

	t.Run("explicit false -> non-nil false", func(t *testing.T) {
		var c DeviceConfig
		if err := json.Unmarshal([]byte(`{"egressRelay":false}`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if c.EgressRelay == nil {
			t.Fatal("explicit egressRelay:false should be non-nil")
		}
		if *c.EgressRelay {
			t.Error("expected false")
		}
	})
}

// TestApplyEgressRelayConfig_NoOpWhenBothNil pins that a device config
// mentioning neither field never touches the config directory at all -- not
// even to write back an unchanged default.
func TestApplyEgressRelayConfig_NoOpWhenBothNil(t *testing.T) {
	dir := t.TempDir()
	if got := applyEgressRelayConfig(dir, &DeviceConfig{DeviceName: "n"}); got != "" {
		t.Errorf("expected no-op result, got %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "egress-relay.yaml")); !os.IsNotExist(err) {
		t.Errorf("expected no egress-relay.yaml to be written, stat err = %v", err)
	}
}

// TestApplyEgressRelayConfig_AppliesAndPreservesOtherField drives
// applyEgressRelayConfig directly (a pure function parameterized by
// relayConfigDir -- see its doc comment for why this is NOT exercised
// through Execute()/network.GetNodeConfigDir() in a test): a device config
// that sets only EgressRelay must persist to egress-relay.yaml, and a LATER
// call that sets only EgressAllowLan must leave the first call's EgressRelay
// value intact (load-modify-save, not a fresh struct that would silently
// flip it back to the default).
func TestApplyEgressRelayConfig_AppliesAndPreservesOtherField(t *testing.T) {
	dir := t.TempDir()

	enable := true
	msg := applyEgressRelayConfig(dir, &DeviceConfig{DeviceName: "n", EgressRelay: &enable})
	if !strings.Contains(msg, "Egress relay enabled") {
		t.Errorf("expected result message to mention egress relay enabled, got %q", msg)
	}

	relay := citadelconfig.LoadEgressRelay(dir)
	if !relay.Enabled {
		t.Fatal("expected egress relay enabled after first call")
	}
	if relay.AllowLAN {
		t.Fatal("expected allow_lan to remain false after first call")
	}

	allowLAN := true
	msg = applyEgressRelayConfig(dir, &DeviceConfig{DeviceName: "n", EgressAllowLan: &allowLAN})
	if !strings.Contains(msg, "LAN/mesh destinations enabled") {
		t.Errorf("expected result message to mention allow_lan enabled, got %q", msg)
	}

	relay = citadelconfig.LoadEgressRelay(dir)
	if !relay.Enabled {
		t.Fatal("expected egress relay to remain enabled after second call (load-modify-save)")
	}
	if !relay.AllowLAN {
		t.Fatal("expected allow_lan enabled after second call")
	}
}

// TestApplyDeviceConfigComposeEnvInjectsWorkspace: the APPLY_DEVICE_CONFIG
// compose-up must export the resolved worker workspace, not rely on the meeting
// compose default (or transcribe's :? guard) (#1783).
func TestApplyDeviceConfigComposeEnvInjectsWorkspace(t *testing.T) {
	workspace := filepath.Join(t.TempDir(), "workspace")
	h := NewConfigHandler(t.TempDir())
	h.WorkspaceDir = workspace

	env := h.applyDeviceConfigComposeEnv([]string{"PATH=/usr/bin", "CITADEL_WORKSPACE=/stale"})
	got, found := "", false
	for _, kv := range env {
		if strings.HasPrefix(kv, "CITADEL_WORKSPACE=") {
			got = strings.TrimPrefix(kv, "CITADEL_WORKSPACE=")
			found = true
		}
	}
	if !found {
		t.Fatal("applyDeviceConfigComposeEnv did not set CITADEL_WORKSPACE")
	}
	if got != workspace {
		t.Errorf("CITADEL_WORKSPACE = %q, want the resolved workspace %q", got, workspace)
	}
}

// TestApplyDeviceConfigComposeEnvOmitsUnsetWorkspace: no workspace configured
// must not become an empty CITADEL_WORKSPACE (which would mount the wrong path
// and defeat transcribe's :? guard).
func TestApplyDeviceConfigComposeEnvOmitsUnsetWorkspace(t *testing.T) {
	h := NewConfigHandler(t.TempDir())
	for _, kv := range h.applyDeviceConfigComposeEnv([]string{"PATH=/usr/bin"}) {
		if strings.HasPrefix(kv, "CITADEL_WORKSPACE=") {
			t.Fatalf("injected %q when no workspace was configured", kv)
		}
	}
}

// TestUpdateManifest_PreservesPinnedModelsAndAgentsProbeUser pins
// citadel-cli#2232: both keys are operator-set in citadel.yaml and must
// survive an APPLY_DEVICE_CONFIG rewrite of the whole file.
func TestUpdateManifest_PreservesPinnedModelsAndAgentsProbeUser(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")

	initial := `node:
  name: existing-node
  tags: [gpu]
pinned_models:
  - org/model-a
  - model-b.gguf
agents_probe_user: operator
`
	if err := os.WriteFile(manifestPath, []byte(initial), 0600); err != nil {
		t.Fatalf("seed manifest: %v", err)
	}

	h := NewConfigHandler(dir)
	if err := h.updateManifest(dir, &DeviceConfig{DeviceName: "existing-node"}); err != nil {
		t.Fatalf("updateManifest: %v", err)
	}

	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var got CitadelManifest
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal round-tripped manifest: %v", err)
	}
	if want := []string{"org/model-a", "model-b.gguf"}; !reflect.DeepEqual(got.PinnedModels, want) {
		t.Fatalf("pinned_models lost in round-trip: got %v, want %v\n%s", got.PinnedModels, want, data)
	}
	if got.AgentsProbeUser != "operator" {
		t.Fatalf("agents_probe_user lost in round-trip: got %q\n%s", got.AgentsProbeUser, data)
	}
}

// TestUpdateManifest_PreservesInferenceConcurrency pins that an
// APPLY_DEVICE_CONFIG round-trip keeps the node's batched inference limits
// (aceteam-ai/aceteam#16052 C1), the #850/#2232 failure mode for any manifest
// key this struct does not model.
func TestUpdateManifest_PreservesInferenceConcurrency(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "citadel.yaml")
	initial := `node:
  name: existing-node
inference_concurrency:
  engines:
    vllm: 16
    llamacpp: 4
  models:
    org/model-a: 24
`
	if err := os.WriteFile(manifestPath, []byte(initial), 0600); err != nil {
		t.Fatalf("seed manifest: %v", err)
	}
	h := NewConfigHandler(dir)
	if err := h.updateManifest(dir, &DeviceConfig{DeviceName: "existing-node"}); err != nil {
		t.Fatalf("updateManifest: %v", err)
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var got CitadelManifest
	if err := yaml.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal round-tripped manifest: %v", err)
	}
	want := &ManifestInferenceConcurrency{
		Engines: map[string]int{"vllm": 16, "llamacpp": 4},
		Models:  map[string]int{"org/model-a": 24},
	}
	if !reflect.DeepEqual(got.InferenceConcurrency, want) {
		t.Fatalf("inference_concurrency lost in round-trip: got %+v, want %+v\n%s", got.InferenceConcurrency, want, data)
	}
}

// TestDeviceConfig_NVRTogglesUnmarshal pins the absent(nil)-vs-explicit pointer
// contract for the #1299 self-heal toggles: an unrelated device-config push
// must not silently flip self-heal or reset the stall dwell.
func TestDeviceConfig_NVRTogglesUnmarshal(t *testing.T) {
	t.Run("absent -> nil", func(t *testing.T) {
		var c DeviceConfig
		if err := json.Unmarshal([]byte(`{"deviceName":"n"}`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if c.NVRSelfHeal != nil {
			t.Errorf("absent nvrSelfHeal should be nil, got %v", *c.NVRSelfHeal)
		}
		if c.NVRStallSeconds != nil {
			t.Errorf("absent nvrStallSeconds should be nil, got %v", *c.NVRStallSeconds)
		}
	})

	t.Run("explicit false/0 -> non-nil", func(t *testing.T) {
		var c DeviceConfig
		if err := json.Unmarshal([]byte(`{"nvrSelfHeal":false,"nvrStallSeconds":0}`), &c); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if c.NVRSelfHeal == nil || *c.NVRSelfHeal {
			t.Error("explicit nvrSelfHeal:false should decode to non-nil false")
		}
		if c.NVRStallSeconds == nil || *c.NVRStallSeconds != 0 {
			t.Error("explicit nvrStallSeconds:0 should decode to non-nil 0")
		}
	})
}

// TestApplyNVRConfig_NoOpWhenBothNil pins that a device config mentioning
// neither toggle never writes nvr.yaml -- not even to persist the default.
func TestApplyNVRConfig_NoOpWhenBothNil(t *testing.T) {
	dir := t.TempDir()
	if got := applyNVRConfig(dir, &DeviceConfig{DeviceName: "n"}); got != "" {
		t.Errorf("expected no-op result, got %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "nvr.yaml")); !os.IsNotExist(err) {
		t.Errorf("expected no nvr.yaml to be written, stat err = %v", err)
	}
}

// TestApplyNVRConfig_AppliesAndPreservesOtherField drives applyNVRConfig
// directly: disabling self-heal must persist, a later dwell-only push must
// leave that disabled value intact (load-modify-save, not a fresh default-on
// struct), and an explicit 0 must clear the dwell override back to the default.
func TestApplyNVRConfig_AppliesAndPreservesOtherField(t *testing.T) {
	dir := t.TempDir()

	disabled := false
	msg := applyNVRConfig(dir, &DeviceConfig{DeviceName: "n", NVRSelfHeal: &disabled})
	if !strings.Contains(msg, "NVR self-heal disabled") {
		t.Errorf("expected result message to mention NVR self-heal disabled, got %q", msg)
	}
	n := citadelconfig.LoadNVR(dir)
	if n.SelfHealEnabled {
		t.Fatal("expected self-heal disabled after first call")
	}
	if n.StallSeconds != 0 {
		t.Fatalf("expected stall override to stay unset after first call, got %d", n.StallSeconds)
	}

	stall := 120
	msg = applyNVRConfig(dir, &DeviceConfig{DeviceName: "n", NVRStallSeconds: &stall})
	if !strings.Contains(msg, "NVR stall threshold set to 120s") {
		t.Errorf("expected result message to mention the new stall threshold, got %q", msg)
	}
	n = citadelconfig.LoadNVR(dir)
	if n.SelfHealEnabled {
		t.Fatal("a dwell-only push re-enabled self-heal (load-modify-save)")
	}
	if n.StallSeconds != 120 {
		t.Fatalf("StallSeconds = %d, want 120", n.StallSeconds)
	}

	zero := 0
	applyNVRConfig(dir, &DeviceConfig{DeviceName: "n", NVRStallSeconds: &zero})
	if n = citadelconfig.LoadNVR(dir); n.StallSeconds != 0 {
		t.Fatalf("explicit 0 should clear the stall override, got %d", n.StallSeconds)
	}
	if n.SelfHealEnabled {
		t.Fatal("clearing the dwell re-enabled self-heal (load-modify-save)")
	}
}
