package platform

import (
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

// revealCommand writes Explorer's command line itself: Explorer parses
// /select,"path" on its own terms, not as a normally quoted argument. A Windows
// path cannot contain a double quote.
func revealCommand(path string, dir bool) (*exec.Cmd, error) {
	root, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return nil, err
	}
	exe := filepath.Join(root, "explorer.exe")
	arg := `"` + path + `"`
	if !dir {
		arg = "/select," + arg
	}
	cmd := exec.Command(exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + exe + `" ` + arg}
	return cmd, nil
}
