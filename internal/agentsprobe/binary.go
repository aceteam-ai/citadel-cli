// internal/agentsprobe/binary.go
//
// A small exported seam over the package's hardened `--version` exec, for
// callers that probe a binary name that is not in the fixed vendorSpecs set
// (the harness registry, citadel-cli#2204). It reuses lookPath, probeVersion
// and buildVersionCmd, so the privilege drop, minimal child env, process-group
// kill and bounded output are the same code, not a copy.
package agentsprobe

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// ErrTargetUnresolved is returned by OptionsForUID when the process is root and
// the account whose binaries should be probed could not be resolved. The caller
// must not exec anything: probing with root's own environment would run a
// target-user-writable binary as root.
var ErrTargetUnresolved = errors.New("probe target user could not be resolved")

// binaryNamePattern accepts a bare executable name only. A name with a path
// separator would turn the probe into "exec this path", which a registry (data)
// must never be able to request.
var binaryNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// probeExec is a seam so a test can observe the exact path that is executed.
var probeExec = probeVersion

// geteuid is a seam so the root-exec rule is testable without being root.
var geteuid = os.Geteuid

// BinaryProbe is the result of probing one binary name.
type BinaryProbe struct {
	// Installed reports whether the binary was found on the probe PATH.
	Installed bool
	// Version is the parsed version number, empty when not installed or when
	// the version exec failed or timed out.
	Version string
	// VersionError is set only when the exec could not start under a privilege
	// drop (see VendorAgent.VersionError).
	VersionError string
}

// ProbeBinary looks binary up on opts.PathEnv (or the process PATH when empty)
// and, when found, runs its `--version` under the same hardening as Probe. It
// never runs anything but `<binary> --version`.
func ProbeBinary(ctx context.Context, binary string, opts Options) (BinaryProbe, error) {
	if !binaryNamePattern.MatchString(binary) {
		return BinaryProbe{}, fmt.Errorf("invalid binary name %q", binary)
	}
	path, err := lookPath(binary, absolutePathEnvFor(runtime.GOOS, opts.PathEnv, os.Getenv("PATH")))
	if err != nil {
		return BinaryProbe{}, nil
	}
	res := BinaryProbe{Installed: true}
	// Running as root with no drop (the target is root itself, or the process
	// tier): refuse a binary a non-root account could have planted or edited,
	// and exec exactly the resolved path that was checked, never the PATH entry
	// the lookup returned. Every component of that path is root-owned and not
	// writable by others, so nobody else can swap it between check and exec.
	if opts.DropTo == nil && geteuid() == 0 {
		resolved, reason := resolveForRootExec(path)
		if reason != "" {
			res.VersionError = reason
			return res, nil
		}
		path = resolved
	}
	res.Version, res.VersionError = probeExec(ctx, path, opts)
	return res, nil
}

// absolutePathEnvFor returns the PATH list the probe may search on goos. On
// Windows the input is returned unchanged: exec.LookPath applies PATHEXT and
// already refuses a relative match, and the override walk in lookPath cannot
// find a Windows binary (no execute bit, no extension search). Elsewhere the
// empty string (meaning the process PATH, processPath) is expanded and every
// empty or relative entry is dropped, because a relative entry depends on the
// current directory and would end the parent-directory walk of the root check
// early. When nothing is dropped the input is returned unchanged so the lookup
// behaves exactly as before. When every entry is dropped the result is a
// separator-only string that matches nothing.
func absolutePathEnvFor(goos, pathEnv, processPath string) string {
	if goos == "windows" {
		return pathEnv
	}
	orig := pathEnv
	if orig == "" {
		orig = processPath
	}
	var keep []string
	dropped := false
	for _, dir := range filepath.SplitList(orig) {
		if dir == "" || !filepath.IsAbs(dir) {
			dropped = true
			continue
		}
		keep = append(keep, dir)
	}
	if !dropped {
		return pathEnv
	}
	if len(keep) == 0 {
		return string(os.PathListSeparator) // searches nothing: lookPath skips empty entries
	}
	return strings.Join(keep, string(os.PathListSeparator))
}

// OptionsForUID decides the Options a caller running as processUID must use to
// probe the node owner's binaries, with the same drop rule the S2 worker uses:
//
//   - root (uid 0): resolve the target user and use Target.probeOptions, which
//     drops to the target's credential when the target is a different non-root
//     account. If the target cannot be resolved the result is
//     ErrTargetUnresolved and the caller must not exec.
//   - any other uid: the process's own environment (zero Options). It cannot
//     drop and does not need to; the binaries it execs run as itself.
//
// resolve is injected so tests never touch passwd or the real node directories.
func OptionsForUID(processUID int, resolve func() (Target, error)) (Options, error) {
	if processUID != 0 {
		return Options{}, nil
	}
	t, err := resolve()
	if err != nil {
		return Options{}, fmt.Errorf("%w: %v", ErrTargetUnresolved, err)
	}
	return t.probeOptions(processUID), nil
}
