// cmd/local_setup_reveal.go
//
// "Show in folder" on the setup page (citadel-cli#2140 S2). The page sends a
// name from a fixed list, never a path; the path is resolved here.
package cmd

import (
	"errors"
	"io/fs"
	"log"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/service"
)

const (
	revealAppSettings = "app_settings:"
	revealLogFolder   = "log_folder"
	revealWorkspace   = "workspace"
)

const (
	revealUnknownCopy = "Citadel can't show that here."
	revealMissingCopy = "That file or folder doesn't exist yet."
	revealFailedCopy  = "Couldn't open the folder. Copy the path and open it yourself."
)

// setupRevealDeps resolve each name and show the result. Nil logDir or
// workspace means this PC has none.
type setupRevealDeps struct {
	env       func() harnessEnv
	logDir    func() (string, error)
	workspace func() string
	show      func(path string) error
}

// revealForSetup shows the named file or folder. Its errors are fixed copy.
func revealForSetup(d setupRevealDeps, target string) error {
	path := ""
	switch {
	case strings.HasPrefix(target, revealAppSettings):
		if h, ok := findHarness(strings.TrimPrefix(target, revealAppSettings)); ok {
			path = h.path(d.env())
		}
	case target == revealLogFolder && d.logDir != nil:
		dir, err := d.logDir()
		if err != nil {
			log.Printf("[setup] show log folder: %v", err)
		}
		path = dir
	case target == revealWorkspace && d.workspace != nil:
		path = d.workspace()
	}
	if path == "" {
		return errors.New(revealUnknownCopy)
	}
	err := d.show(path)
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New(revealMissingCopy)
	}
	if err != nil {
		log.Printf("[setup] show in folder: %v", err)
		return errors.New(revealFailedCopy)
	}
	return nil
}

// setupLogDir is where the per-user worker writes its logs. Linux has no
// per-user worker, so no folder.
func setupLogDir(goos string) func() (string, error) {
	switch goos {
	case "windows":
		return func() (string, error) {
			dir, err := userWorkerNodeDir()
			if err != nil {
				return "", err
			}
			return filepath.Dir(backgroundLogPath(dir)), nil
		}
	case "darwin":
		return func() (string, error) {
			a, err := service.NewUserLaunchAgent()
			if err != nil {
				return "", err
			}
			return a.LogDir(), nil
		}
	}
	return nil
}
