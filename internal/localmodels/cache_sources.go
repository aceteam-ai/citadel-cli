package localmodels

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

const maxCacheSettingsBytes = 64 << 10

type cacheSourceSettings struct {
	Paths []string `json:"paths"`
}

// LoadCacheSources reads the caller's private, ordered local cache paths.
// No network or account credentials are stored in this file.
func LoadCacheSources(settingsPath string) ([]string, error) {
	if !filepath.IsAbs(settingsPath) {
		return nil, fmt.Errorf("model cache settings path must be absolute")
	}
	file, err := platform.OpenPrivateFile(settingsPath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open model cache settings: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxCacheSettingsBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read model cache settings: %w", err)
	}
	if len(data) > maxCacheSettingsBytes {
		return nil, fmt.Errorf("model cache settings are too large")
	}
	var settings cacheSourceSettings
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("decode model cache settings: %w", err)
	}
	if len(settings.Paths) > 64 {
		return nil, fmt.Errorf("too many model cache sources")
	}
	for _, source := range settings.Paths {
		if !filepath.IsAbs(source) || filepath.Clean(source) != source {
			return nil, fmt.Errorf("invalid model cache source path")
		}
	}
	return settings.Paths, nil
}

// AddCacheSource records an existing local path. UNC paths use the operating
// system's saved credentials; Citadel stores no SMB secrets.
func AddCacheSource(settingsPath, source string) error {
	if !filepath.IsAbs(settingsPath) || !filepath.IsAbs(source) {
		return fmt.Errorf("model cache paths must be absolute")
	}
	source = filepath.Clean(source)
	info, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("open model cache source: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("model cache source is not a directory")
	}
	dir := filepath.Dir(settingsPath)
	if err := platform.EnsurePrivateDir(filepath.Dir(dir)); err != nil {
		return fmt.Errorf("secure local state directory: %w", err)
	}
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return fmt.Errorf("secure model cache settings directory: %w", err)
	}
	paths, err := LoadCacheSources(settingsPath)
	if err != nil {
		return err
	}
	for _, existing := range paths {
		if existing == source {
			return nil
		}
	}
	if len(paths) >= 64 {
		return fmt.Errorf("too many model cache sources")
	}
	data, err := json.Marshal(cacheSourceSettings{Paths: append(paths, source)})
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, ".cache-sources-")
	if err != nil {
		return err
	}
	name := temp.Name()
	defer os.Remove(name)
	if err := platform.SecurePrivateFile(name); err != nil {
		_ = temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(name, settingsPath)
}
