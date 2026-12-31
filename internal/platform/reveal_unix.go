//go:build !windows

package platform

import (
	"os/exec"
	"path/filepath"
	"runtime"
)

func revealCommand(path string, dir bool) (*exec.Cmd, error) {
	return revealCommandFor(runtime.GOOS, path, dir), nil
}

func revealCommandFor(goos, path string, dir bool) *exec.Cmd {
	if goos == "darwin" {
		if dir {
			// Finder by name, so a folder that looks like an app is not started.
			return exec.Command("open", "-a", "Finder", path)
		}
		return exec.Command("open", "-R", path)
	}
	if !dir {
		path = filepath.Dir(path)
	}
	return exec.Command("xdg-open", path)
}
