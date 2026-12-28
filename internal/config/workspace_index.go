package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// WorkspaceIndex is the per-node opt-out for keeping the node workspace indexed
// by `citadel work` (citadel-cli#2446). The default is ON: a running worker
// watches its own workspace and keeps the node-local semantic index current, so
// a file written there becomes searchable without a manual `citadel rag index`.
// Unlike roots.yaml (an allowlist the operator grows), this file only ever turns
// the default off.
type WorkspaceIndex struct {
	// Disabled stops the worker from watching and indexing the workspace.
	// Authorized search roots are still watched.
	Disabled bool `yaml:"disabled" json:"disabled"`
}

const workspaceIndexFile = "workspace_index.yaml"

// LoadWorkspaceIndexFrom reads the setting from the FIRST dir in dirs that has a
// workspace_index.yaml (most authoritative first, like LoadRootsFrom). No file
// anywhere means the default (enabled). A file that exists but cannot be read or
// parsed counts as Disabled: the operator wrote something there, and the only
// thing this file can say is "off", so a damaged opt-out must not index.
func LoadWorkspaceIndexFrom(dirs ...string) *WorkspaceIndex {
	for _, d := range dirs {
		if d == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(d, workspaceIndexFile))
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return &WorkspaceIndex{Disabled: true}
		}
		w := &WorkspaceIndex{}
		if err := yaml.Unmarshal(data, w); err != nil {
			return &WorkspaceIndex{Disabled: true}
		}
		return w
	}
	return &WorkspaceIndex{}
}

// SaveWorkspaceIndex writes the setting to configDir.
func SaveWorkspaceIndex(configDir string, w *WorkspaceIndex) error {
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := yaml.Marshal(w)
	if err != nil {
		return fmt.Errorf("marshal workspace index: %w", err)
	}
	return os.WriteFile(filepath.Join(configDir, workspaceIndexFile), data, 0o644)
}
