package platform

import (
	"os"
	"path/filepath"
)

// RevealPath shows path in the file manager: a folder is opened, a file is
// shown in its folder and never opened itself. path must exist and be absolute.
func RevealPath(path string) error {
	if !filepath.IsAbs(path) {
		return &os.PathError{Op: "reveal", Path: path, Err: os.ErrInvalid}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	cmd, err := revealCommand(filepath.Clean(path), fi.IsDir())
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Explorer exits non-zero even when it worked, so the exit code says nothing.
	go func() { _ = cmd.Wait() }()
	return nil
}
