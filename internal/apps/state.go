package apps

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/services"
)

// InstalledApp records the runtime state of a deployed app.
type InstalledApp struct {
	Name         string `json:"name"`
	Image        string `json:"image"`
	ContainerID  string `json:"container_id"`
	HostPort     int    `json:"host_port"`
	HostNetwork  bool   `json:"host_network,omitempty"`
	NetworkError string `json:"network_error,omitempty"`
	// PendingAttempt binds a host-network install's recovery label to one
	// install attempt, so recovery never adopts a container from another one.
	PendingAttempt string `json:"pending_attempt,omitempty"`
}

// State persists the set of installed apps and their port assignments.
type State struct {
	Apps map[string]InstalledApp `json:"apps"`

	mu   sync.RWMutex
	path string
	base map[string]InstalledApp
}

// ErrStateConflict means a saved app changed after this state was loaded.
var ErrStateConflict = errors.New("app state changed during save")

// appsBaseDir returns ~/.citadel/apps.
func appsBaseDir() (string, error) {
	home, err := platform.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}
	return filepath.Join(home, ".citadel", "apps"), nil
}

// statePath returns the path to the state file.
func statePath() (string, error) {
	base, err := appsBaseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "state.json"), nil
}

// AppDir returns the root directory for a specific app (~/.citadel/apps/<name>/).
func AppDir(appName string) (string, error) {
	base, err := appsBaseDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, appName), nil
}

// AppDataDir returns the data directory for a specific app.
func AppDataDir(appName string) (string, error) {
	appDir, err := AppDir(appName)
	if err != nil {
		return "", err
	}
	return filepath.Join(appDir, "data"), nil
}

// LoadState reads the state file from disk. If the file does not exist,
// an empty state is returned.
func LoadState() (*State, error) {
	p, err := statePath()
	if err != nil {
		return nil, err
	}
	return loadStateAt(p)
}

func loadStateAt(p string) (*State, error) {
	s := &State{
		Apps: make(map[string]InstalledApp),
		path: p,
	}

	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return nil, fmt.Errorf("failed to read state file: %w", err)
	}

	if err := json.Unmarshal(data, &s.Apps); err != nil {
		return nil, fmt.Errorf("failed to parse state file: %w", err)
	}
	s.base = copyApps(s.Apps)
	return s, nil
}

// reload reads the file this state was loaded from, so a caller can apply one
// change to the latest copy instead of saving a stale snapshot over changes
// another process made in the meantime.
func (s *State) reload() (*State, error) {
	return loadStateAt(s.path)
}

// RefreshApp adopts one app's latest persisted record and save baseline.
// Other pending changes in this snapshot are retained for Save to merge.
func (s *State) RefreshApp(name string) error {
	latest, err := s.reload()
	if err != nil {
		return err
	}
	app, present := latest.Get(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.base == nil {
		s.base = make(map[string]InstalledApp)
	}
	if present {
		s.Apps[name] = app
		s.base[name] = app
	} else {
		delete(s.Apps, name)
		delete(s.base, name)
	}
	return nil
}

func copyApps(apps map[string]InstalledApp) map[string]InstalledApp {
	copied := make(map[string]InstalledApp, len(apps))
	for k, v := range apps {
		copied[k] = v
	}
	return copied
}

// replaceApps copies another state's records into this one.
func (s *State) replaceApps(other *State) {
	other.mu.RLock()
	copied := copyApps(other.Apps)
	other.mu.RUnlock()
	s.mu.Lock()
	s.Apps = copied
	s.base = copyApps(copied)
	s.mu.Unlock()
}

// Save applies this snapshot's changes to the latest state under the same
// cross-process lock used by every app state writer. Disjoint app updates are
// kept; a concurrent change to the same app is refused.
func (s *State) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create state directory: %w", err)
	}
	return withStateFileLock(s.path, func() error {
		latest, err := s.reload()
		if err != nil {
			return err
		}
		for name, previous := range s.base {
			current, present := s.Apps[name]
			if present && current == previous {
				continue
			}
			stored, storedPresent := latest.Apps[name]
			if !storedPresent || stored != previous {
				if !present && !storedPresent || present && storedPresent && stored == current {
					continue
				}
				return fmt.Errorf("%w: %s", ErrStateConflict, name)
			}
			if present {
				latest.Apps[name] = current
			} else {
				delete(latest.Apps, name)
			}
		}
		for name, current := range s.Apps {
			if _, known := s.base[name]; known {
				continue
			}
			if stored, exists := latest.Apps[name]; exists && stored != current {
				return fmt.Errorf("%w: %s", ErrStateConflict, name)
			}
			latest.Apps[name] = current
		}
		data, err := json.MarshalIndent(latest.Apps, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal state: %w", err)
		}
		// The shared lock also serializes access to the existing temporary
		// path used by app state writers.
		tmp := s.path + ".tmp"
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			return fmt.Errorf("failed to write state file: %w", err)
		}
		if err := os.Rename(tmp, s.path); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("failed to finalize state file: %w", err)
		}
		s.Apps = copyApps(latest.Apps)
		s.base = copyApps(latest.Apps)
		return nil
	})
}

// Get returns the InstalledApp for the given name, or false if not installed.
func (s *State) Get(name string) (InstalledApp, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	app, ok := s.Apps[name]
	return app, ok
}

// Set records an installed app.
func (s *State) Set(app InstalledApp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Apps[app.Name] = app
}

// Remove deletes an app from the state.
func (s *State) Remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.Apps, name)
}

// InstalledNames returns the names of all installed apps in no particular order.
func (s *State) InstalledNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.Apps))
	for k := range s.Apps {
		names = append(names, k)
	}
	return names
}

// portRange defines the auto-allocation range for app host ports.
const (
	portRangeStart = 8100
	portRangeEnd   = 8199
)

// AllocatePort returns the next available port in the 8100-8199 range
// that is not already used by an installed app. It returns an error
// if the range is exhausted. Ports reserved by citadel's own services that
// happen to fall inside this range (e.g. the TEI embedding upstream 8102 and
// the transcribe sidecar 8101) are skipped so a dynamically allocated app can
// never collide with them.
func (s *State) AllocatePort() (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	used := make(map[int]bool, len(s.Apps))
	for _, app := range s.Apps {
		used[app.HostPort] = true
	}
	reserved := services.InRangeReservedHostPorts()

	for port := portRangeStart; port <= portRangeEnd; port++ {
		if !used[port] && !reserved[port] {
			return port, nil
		}
	}
	return 0, fmt.Errorf("no available ports in range %d-%d", portRangeStart, portRangeEnd)
}
