package config

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// NVR controls the nvr module's per-camera self-heal monitor (citadel-cli#1295,
// #1299). Self-heal is DEFAULT ON for a node that has the NVR module: the
// module's presence is the opt-in (the owner explicitly installed a
// surveillance NVR and wants it to keep recording unattended). This file is the
// per-node override so an operator or the platform can turn it off -- or tune
// the stall dwell -- without editing the managed systemd unit's Environment=,
// which is otherwise the only way to reach the CITADEL_NVR_SELF_HEAL /
// CITADEL_NVR_STALL_SECONDS env vars on a fleet node.
//
// It mirrors energy.yaml/telemetry.yaml: the env var still wins when set, the
// persisted file applies otherwise, and the built-in default (ON) applies when
// neither wrote a value.
type NVR struct {
	// SelfHealEnabled gates the whole per-camera stall detector + automatic
	// wyze-bridge restart. Default true (opt-out): only an explicit false here
	// (or a falsey CITADEL_NVR_SELF_HEAL) disables it.
	SelfHealEnabled bool `yaml:"self_heal_enabled" json:"self_heal_enabled"`
	// StallSeconds overrides the 5-minute stall dwell: how long a camera must
	// report zero frames before the first bridge restart. 0 (the default) keeps
	// the built-in dwell; a non-positive value is treated as unset by the
	// resolver, so clearing it restores the default rather than a 0s dwell.
	StallSeconds int `yaml:"stall_seconds,omitempty" json:"stall_seconds,omitempty"`
}

const nvrFile = "nvr.yaml"

// DefaultNVR returns NVR with self-heal enabled and the built-in stall dwell:
// the shipped default (#1295). A missing or partial file preserves these.
func DefaultNVR() *NVR {
	return &NVR{SelfHealEnabled: true}
}

// LoadNVR reads nvr settings from the config directory. A missing file returns
// defaults (self-heal ON). Partial files preserve defaults for absent keys
// (unmarshal into a pre-initialized struct), mirroring LoadEnergy/LoadTelemetry
// -- so `stall_seconds: 120` alone does not silently disable self-heal.
func LoadNVR(configDir string) *NVR {
	n := DefaultNVR()

	data, err := os.ReadFile(filepath.Join(configDir, nvrFile))
	if err != nil {
		return n
	}

	// yaml.Unmarshal only overwrites keys present in the file, so an absent key
	// keeps its default (true for self_heal_enabled) value.
	_ = yaml.Unmarshal(data, n)
	return n
}

// SaveNVR writes nvr settings to the config directory. The
// APPLY_DEVICE_CONFIG handler calls this when the platform pushes a toggle.
func SaveNVR(configDir string, n *NVR) error {
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	data, err := yaml.Marshal(n)
	if err != nil {
		return fmt.Errorf("marshal nvr: %w", err)
	}

	return os.WriteFile(filepath.Join(configDir, nvrFile), data, 0644)
}
