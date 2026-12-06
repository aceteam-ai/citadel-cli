package acpsession

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

// EnvNames is the entire set of environment variable names the child receives.
// Nothing else from this process, a prompt or the ACP stream is passed on.
var EnvNames = []string{"HOME", "PATH", "USER", "LOGNAME", "LANG", "TERM", "NO_COLOR"}

// Identity is the OS identity the harness runs as: the invoking user, whose
// home holds the harness's own signed-in seat. There is no privilege drop and
// no other user in this slice.
type Identity struct {
	User string
	Home string
	// Path is the PATH handed to the child (absolute entries only).
	Path string
}

// CurrentIdentity returns the invoking user's identity. The home is the
// user's passwd home unless homeOverride is set, and the override must be an
// absolute, existing directory that others cannot write. A root process is
// refused: a seat belongs to a person, and running a harness as root would
// make the harness's reach root's reach.
func CurrentIdentity(homeOverride, processPath string) (Identity, error) {
	if os.Geteuid() == 0 {
		return Identity{}, errors.New("the ACP supervisor must not run as root")
	}
	u, err := user.Current()
	if err != nil || u.Username == "" {
		return Identity{}, errors.New("the invoking user could not be resolved")
	}
	home := u.HomeDir
	if homeOverride != "" {
		home = homeOverride
	}
	id := Identity{User: u.Username, Home: home, Path: SanitizePath(processPath)}
	if err := id.Validate(); err != nil {
		return Identity{}, err
	}
	return id, nil
}

// Validate checks the identity is usable and safe to render into an env.
func (id Identity) Validate() error {
	clean := func(s string) bool { return s != "" && !strings.ContainsAny(s, "\x00\r\n=") }
	if !clean(id.User) || !clean(id.Home) || strings.ContainsAny(id.Path, "\x00\r\n") || id.Path == "" {
		return errors.New("identity has an empty or malformed user, home or PATH")
	}
	if !filepath.IsAbs(id.Home) || filepath.Clean(id.Home) != id.Home {
		return errors.New("home must be a clean absolute path")
	}
	st, err := os.Stat(id.Home)
	if err != nil || !st.IsDir() {
		return errors.New("home is not a directory")
	}
	if st.Mode().Perm()&0o002 != 0 {
		return errors.New("home is writable by everyone")
	}
	if !ownedByCurrentUser(st) {
		return errors.New("home is not owned by the invoking user")
	}
	return nil
}

// SanitizePath keeps only the absolute entries of a PATH list.
func SanitizePath(p string) string {
	var out []string
	for _, e := range strings.Split(p, string(os.PathListSeparator)) {
		if e != "" && filepath.IsAbs(e) && !strings.ContainsAny(e, "\x00\r\n") {
			out = append(out, e)
		}
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// Env builds the child's entire environment from the identity.
func (id Identity) Env() []string {
	return []string{
		"HOME=" + id.Home, "PATH=" + id.Path, "USER=" + id.User, "LOGNAME=" + id.User,
		"LANG=C.UTF-8", "TERM=dumb", "NO_COLOR=1",
	}
}
