package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// BorrowServe controls whether this node SERVES peer-service borrow requests
// (embedding and transcription over the mesh to a same-owner peer,
// citadel-cli#1289). Serving lets a same-owner peer use this node's loopback
// services and GPU, so it is default-OFF: a node serves only when the operator
// turns it on.
//
// It replaces the CITADEL_BORROW_SERVE environment variable. The variable is
// still honoured for one release when the file does not set the key; when the
// file sets it, the file wins.
type BorrowServe struct {
	// Enabled turns serving on. nil means "not set in the file", which defers to
	// the deprecated environment variable and then to the default (off).
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// BorrowServeFile is the file name in the node config directory.
const BorrowServeFile = "borrow-serve.yaml"

// BorrowServeEnvVar is the deprecated environment toggle.
const BorrowServeEnvVar = "CITADEL_BORROW_SERVE"

// Sources ResolveBorrowServe reports for its decision.
const (
	BorrowServeSourceConfig  = "config"
	BorrowServeSourceEnv     = "env"
	BorrowServeSourceDefault = "default"
	BorrowServeSourceInvalid = "invalid_config"
)

// LoadBorrowServe reads borrow-serve.yaml from configDir. A missing file is
// not an error and returns an unset value. An unreadable or malformed file
// returns an error.
func LoadBorrowServe(configDir string) (*BorrowServe, error) {
	b := &BorrowServe{}
	data, err := os.ReadFile(filepath.Join(configDir, BorrowServeFile))
	if errors.Is(err, fs.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", BorrowServeFile, err)
	}
	if err := yaml.Unmarshal(data, b); err != nil {
		return nil, fmt.Errorf("parse %s: %w", BorrowServeFile, err)
	}
	return b, nil
}

// SaveBorrowServe writes borrow-serve.yaml to configDir.
func SaveBorrowServe(configDir string, b *BorrowServe) error {
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := yaml.Marshal(b)
	if err != nil {
		return fmt.Errorf("marshal borrow serve config: %w", err)
	}
	return os.WriteFile(filepath.Join(configDir, BorrowServeFile), data, 0o644)
}

// ResolveBorrowServe decides whether borrow serving is on, and why.
//
//   - The file sets enabled: the file value wins, whatever the env says.
//   - The file is unreadable or malformed: off (fail closed), source
//     BorrowServeSourceInvalid. The env cannot turn on a node whose operator
//     config cannot be read.
//   - The file is absent or does not set the key: the deprecated env value
//     (truthy 1/true/yes/on) decides, source BorrowServeSourceEnv when set.
//   - Neither: off, source BorrowServeSourceDefault.
//
// envValue is the raw CITADEL_BORROW_SERVE value; the caller reads the
// environment so tests never depend on the host's.
func ResolveBorrowServe(configDir, envValue string) (enabled bool, source string) {
	b, err := LoadBorrowServe(configDir)
	if err != nil {
		return false, BorrowServeSourceInvalid
	}
	if b.Enabled != nil {
		return *b.Enabled, BorrowServeSourceConfig
	}
	if v := strings.TrimSpace(envValue); v != "" {
		return borrowServeTruthy(v), BorrowServeSourceEnv
	}
	return false, BorrowServeSourceDefault
}

// borrowServeTruthy matches update.IsTruthy (1/true/yes/on, case-insensitive)
// without importing internal/update into config.
func borrowServeTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
