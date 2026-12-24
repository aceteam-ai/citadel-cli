// internal/platform/cobrowse_profile_pipe.go
//
// Saved-profile sessions are driven over a private pipe instead of a loopback
// TCP automation port (citadel-cli#2597), because any local process can attach
// to a port and read the unlocked profile's cookies. See internal/cdppipe.
//
// This does not isolate the profile from the node's own user: such a process
// can still read the 0700 working dir or trace the browser. That needs the
// dedicated browser user, which is not built yet. Root is out of scope.
package platform

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
)

// profilePipeRequired makes the pipe mandatory for saved-profile sessions on
// this OS. There is no TCP fallback: a launch that cannot use it is refused.
const profilePipeRequired = cdppipe.Supported

// ProfileIsolationNone means other processes of the node's user can still
// reach an unlocked profile.
const ProfileIsolationNone = "none"

// ProfileIsolation is the profile_isolation capability. It stays "none" on
// every OS until the browser also runs as its own user: the pipe alone must
// not switch off the platform's warning about local access.
func ProfileIsolation() string { return ProfileIsolationNone }

var errPipeRefused = errors.New("saved profile refused: this browser runner cannot use a private automation pipe")

// profilePipe is one launch's pipe. A nil *profilePipe is a TCP launch, and its
// methods do nothing.
type profilePipe struct {
	broker *cdppipe.Broker
	child  []*os.File
}

func newProfilePipe() (*profilePipe, error) {
	in, out, child, err := cdppipe.NewPair()
	if err != nil {
		return nil, err
	}
	return &profilePipe{broker: cdppipe.New(in, out), child: child}, nil
}

// closeChild drops the node's copies of the browser's ends, so the browser's
// exit is seen as the end of the pipe.
func (p *profilePipe) closeChild() {
	if p == nil {
		return
	}
	for _, f := range p.child {
		_ = f.Close()
	}
	p.child = nil
}

func (p *profilePipe) Close() {
	if p == nil {
		return
	}
	p.closeChild()
	p.broker.Close()
}

// systemBrowserBinaries are the real browsers behind the distribution launcher
// scripts that do not sit next to them.
var systemBrowserBinaries = map[string][]string{
	"chromium":         {"/usr/lib/chromium/chromium", "/usr/lib64/chromium-browser/chromium-browser", "/snap/bin/chromium"},
	"chromium-browser": {"/usr/lib/chromium-browser/chromium-browser", "/usr/lib64/chromium-browser/chromium-browser", "/snap/bin/chromium"},
}

// pipeBrowserBinary resolves name to the browser executable itself. Launcher
// scripts are skipped because they start helpers (google-chrome runs two cat
// processes) that would inherit the pipe; an unknown script is refused.
func pipeBrowserBinary(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	if isELF(path) {
		return path, nil
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(real)
	candidates := []string{filepath.Join(dir, "chrome"), filepath.Join(dir, "msedge")}
	candidates = append(candidates, systemBrowserBinaries[filepath.Base(real)]...)
	for _, c := range candidates {
		if isELF(c) {
			return c, nil
		}
	}
	return "", fmt.Errorf("saved profile refused: %s is a launcher script; set %s to the browser executable it starts", path, EnvCobrowseBrowser)
}

func isELF(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	magic := make([]byte, 4)
	_, err = io.ReadFull(f, magic)
	return err == nil && bytes.Equal(magic, []byte("\x7fELF"))
}
