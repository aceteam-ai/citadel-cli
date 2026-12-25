package localmodels

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

const keptModelFileName = "kept-model.json"

// KeptModel is a model to run in the background: what a detached host is
// started with. Saved, it is the model the user asked to have back after they
// sign in again. No file means none, which is the default.
type KeptModel struct {
	Path        string `json:"path"`
	Alias       string `json:"alias"`
	Variant     string `json:"variant"`
	IdleTimeout string `json:"idle_timeout"`
	// AddedAutostart records that keeping this model created the sign-in
	// entry, so forgetting the model may remove it again.
	AddedAutostart bool `json:"added_autostart,omitempty"`
}

// LoadKeptModel returns the kept model, or nil when there is none.
func LoadKeptModel(dir string) (*KeptModel, error) {
	path := filepath.Join(dir, keptModelFileName)
	if err := platform.ValidatePrivateFile(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("read the kept model: %w", err)
	}
	data, err := readBounded(path, 64<<10)
	if err != nil {
		return nil, fmt.Errorf("read the kept model: %w", err)
	}
	var kept KeptModel
	if err := json.Unmarshal(data, &kept); err != nil || !filepath.IsAbs(kept.Path) || !ValidModelAlias(kept.Alias) {
		return nil, fmt.Errorf("the kept model setting in %s is damaged", path)
	}
	return &kept, nil
}

// SaveKeptModel replaces the kept model.
func SaveKeptModel(dir string, kept KeptModel) error {
	data, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	return writePrivateFileAtomic(dir, keptModelFileName, data)
}

// ForgetKeptModel removes the kept model, if any.
func ForgetKeptModel(dir string) error {
	if err := os.Remove(filepath.Join(dir, keptModelFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
