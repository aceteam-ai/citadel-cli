package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/update"
)

// localUpdateCheckState belongs to the invoking OS user, including on a PC
// that has never enrolled a node. Missing state means checks are on.
type localUpdateCheckState struct {
	Enabled         bool      `json:"enabled"`
	LastCheck       time.Time `json:"last_check,omitempty"`
	LastSeenVersion string    `json:"last_seen_version,omitempty"`
}

var localUpdateStateMu sync.Mutex

func localUpdateStatePath() string {
	return filepath.Join(localUpdateStateDir(), "update-check.json")
}

func localUpdateStateDir() string {
	return filepath.Join(localStateDir(), "updates")
}

func readLocalUpdateState() (localUpdateCheckState, error) {
	parent := localStateDir()
	if err := platform.ValidateSettingsParent(parent); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return localUpdateCheckState{Enabled: true}, nil
		}
		return localUpdateCheckState{}, err
	}
	if err := platform.ValidatePrivateDir(localUpdateStateDir()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return localUpdateCheckState{Enabled: true}, nil
		}
		return localUpdateCheckState{}, err
	}
	f, err := platform.OpenPrivateFile(localUpdateStatePath())
	if errors.Is(err, os.ErrNotExist) {
		return localUpdateCheckState{Enabled: true}, nil
	}
	if err != nil {
		return localUpdateCheckState{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return localUpdateCheckState{}, err
	}
	if len(data) > 4096 {
		return localUpdateCheckState{}, fmt.Errorf("local update state is too large")
	}
	var state localUpdateCheckState
	if err := json.Unmarshal(data, &state); err != nil {
		return localUpdateCheckState{}, fmt.Errorf("invalid local update state: %w", err)
	}
	return state, nil
}

func writeLocalUpdateState(state localUpdateCheckState) error {
	parent := localStateDir()
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	if err := platform.ValidateSettingsParent(parent); err != nil {
		return err
	}
	dir := localUpdateStateDir()
	if err := platform.EnsurePrivateDir(dir); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".update-check-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := platform.SecurePrivateFile(f.Name()); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), localUpdateStatePath())
}

func setLocalUpdateEnabled(enabled bool) error {
	localUpdateStateMu.Lock()
	defer localUpdateStateMu.Unlock()
	state, err := readLocalUpdateState()
	if err != nil {
		return err
	}
	state.Enabled = enabled
	if !enabled {
		state.LastSeenVersion = ""
	}
	return writeLocalUpdateState(state)
}

type localReleaseChecker interface {
	CheckForUpdate() (*update.Release, error)
	VerifyReleaseSignature(*update.Release) error
}

// checkLocalSignedUpdate runs only from the setup page owner. It reserves one
// daily attempt before network access, then offers only a verified release.
func checkLocalSignedUpdate(ctx context.Context, checker localReleaseChecker, now time.Time) error {
	localUpdateStateMu.Lock()
	state, err := readLocalUpdateState()
	if err != nil || !state.Enabled || now.Sub(state.LastCheck) < 24*time.Hour || ctx.Err() != nil {
		localUpdateStateMu.Unlock()
		return err
	}
	state.LastCheck = now
	if err := writeLocalUpdateState(state); err != nil {
		localUpdateStateMu.Unlock()
		return err
	}
	localUpdateStateMu.Unlock()

	release, checkErr := checker.CheckForUpdate()
	if checkErr == nil && release != nil {
		checkErr = checker.VerifyReleaseSignature(release)
	}
	localUpdateStateMu.Lock()
	defer localUpdateStateMu.Unlock()
	state, err = readLocalUpdateState()
	if err != nil || !state.Enabled {
		return err
	}
	if checkErr == nil {
		state.LastSeenVersion = ""
		if release != nil {
			state.LastSeenVersion = release.TagName
		}
		if err := writeLocalUpdateState(state); err != nil {
			return err
		}
	}
	return checkErr
}

func runLocalUpdateChecks(ctx context.Context) {
	if !update.IsReleaseVersion(Version) || noAutoUpdate || update.IsTruthy(os.Getenv("CITADEL_NO_AUTO_UPDATE")) {
		return
	}
	checker := update.NewClientWithTimeout(Version, 10*time.Second)
	check := func() {
		if err := checkLocalSignedUpdate(ctx, checker, time.Now()); err != nil {
			Debug("local update check: %v", err)
		}
	}
	check()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

func localUpdateStateForSetup() (*update.State, error) {
	localUpdateStateMu.Lock()
	defer localUpdateStateMu.Unlock()
	state, err := readLocalUpdateState()
	if err != nil {
		return nil, err
	}
	available := state.LastSeenVersion
	if newer, err := update.IsNewerVersion(Version, available); available == "" || err != nil || !newer {
		available = ""
	}
	return &update.State{AutoUpdate: state.Enabled, AvailableUpdate: available}, nil
}

func localUpdateCapability() update.SelfUpdateCapability {
	// The local switch controls checks only. Installation remains a separate
	// action and may require a package manager or administrator.
	return update.SelfUpdateCapability{State: update.SelfUpdateAvailable}
}
