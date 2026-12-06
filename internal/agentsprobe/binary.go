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
	"regexp"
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
	path, err := lookPath(binary, opts.PathEnv)
	if err != nil {
		return BinaryProbe{}, nil
	}
	res := BinaryProbe{Installed: true}
	// Running as root with no drop (the target is root itself, or the process
	// tier): refuse a binary a non-root account could have planted or edited.
	if opts.DropTo == nil && geteuid() == 0 {
		if reason := unsafeForRootExec(path); reason != "" {
			res.VersionError = reason
			return res, nil
		}
	}
	res.Version, res.VersionError = probeVersion(ctx, path, opts)
	return res, nil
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
