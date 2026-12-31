// internal/platform/cobrowse_external_protocol.go
//
// Blocked external-protocol launch for effect-guard browsers (citadel-cli#2179).
//
// The effect guard sees network requests only. A page link or script to an
// external protocol (zoommtg:, mailto:, any scheme an installed program
// registered) never reaches the proxy: Chrome on Linux hands it to another
// program by running xdg-open (xdg-email for mailto), either after its
// "Open xdg-open?" prompt or at once for an origin the profile allowed. A
// browser launched with NoExternalProtocols finds a refusing program under
// each of those names first on its PATH, so no handler is ever started.

package platform

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// noExternalDirName is the directory, inside the session's working dir, that
// holds the refusing launchers. It lives and dies with the session dir, so a
// browser detached across a worker restart keeps it.
const noExternalDirName = ".citadel-no-external"

// externalLaunchers are the programs Chrome on Linux runs to give a URL to
// another application.
var externalLaunchers = []string{"xdg-open", "xdg-email"}

// refuserCandidates are absolute paths of a program that only exits non-zero.
// The launchers are symlinks to it, so a noexec session dir cannot make the
// browser's PATH search skip them and fall through to the real launcher.
var refuserCandidates = []string{"/usr/bin/false", "/bin/false"}

// externalProtocolBrowserNames are the browser executables (not launcher
// scripts or sandbox wrappers) whose external-protocol path is the PATH
// lookup above. A snap or flatpak browser starts its own launcher from inside
// its sandbox, so it is refused rather than trusted.
var externalProtocolBrowserNames = map[string]bool{
	"chrome": true, "chromium": true, "chromium-browser": true, "msedge": true,
}

// errExternalProtocolsNotBlocked fails a launch whose runner could not keep
// the browser from starting external protocol handlers.
var errExternalProtocolsNotBlocked = errors.New("session refused: this browser launch cannot block external protocol handlers")

// externalProtocolBrowser resolves a discovered browser to the executable a
// blocked launch starts directly, so no wrapper script can reset its PATH.
func externalProtocolBrowser(name string) (string, error) {
	bin, err := pipeBrowserBinary(name)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return "", err
	}
	if !externalProtocolBrowserNames[filepath.Base(real)] {
		return "", fmt.Errorf("%w: %s is not a browser executable", errExternalProtocolsNotBlocked, real)
	}
	return bin, nil
}

// withExternalLaunchersBlocked writes the refusing launchers under sessionDir
// and returns env with their directory first on PATH.
func withExternalLaunchersBlocked(env []string, sessionDir string) ([]string, error) {
	refuser := ""
	for _, c := range refuserCandidates {
		if fi, err := os.Stat(c); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			refuser = c
			break
		}
	}
	if refuser == "" {
		return nil, fmt.Errorf("%w: no %s found", errExternalProtocolsNotBlocked, strings.Join(refuserCandidates, " or "))
	}
	refuserReal, err := filepath.EvalSymlinks(refuser)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errExternalProtocolsNotBlocked, err)
	}
	dir := filepath.Join(sessionDir, noExternalDirName)
	// A restored profile may carry an old copy. Start from nothing.
	if err := os.RemoveAll(dir); err != nil {
		return nil, fmt.Errorf("%w: %v", errExternalProtocolsNotBlocked, err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("%w: %v", errExternalProtocolsNotBlocked, err)
	}
	for _, name := range externalLaunchers {
		link := filepath.Join(dir, name)
		if err := os.Symlink(refuser, link); err != nil {
			return nil, fmt.Errorf("%w: %v", errExternalProtocolsNotBlocked, err)
		}
		if target, err := filepath.EvalSymlinks(link); err != nil || target != refuserReal {
			return nil, fmt.Errorf("%w: %s does not resolve to %s", errExternalProtocolsNotBlocked, name, refuserReal)
		}
	}
	path := ""
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			path = strings.TrimPrefix(kv, "PATH=")
			continue
		}
		out = append(out, kv)
	}
	if path == "" {
		// The search an unset PATH gets, kept behind the refusing launchers.
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	return append(out, "PATH="+dir+string(os.PathListSeparator)+path), nil
}
