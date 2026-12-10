package toolchain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrNixUnavailable reports that the node has no nix for the worker's user.
var ErrNixUnavailable = errors.New("nix is not available to this user")

// ErrRootRequired reports an ensure step that could only succeed with elevated
// rights. This package refuses those steps instead of asking for them.
var ErrRootRequired = errors.New("toolchain ensure would need elevated rights")

// Mode is how the pinned flake is materialized.
type Mode string

const (
	// ModeBuild only builds the pinned flake attribute, leaving the node's
	// profiles untouched.
	ModeBuild Mode = "build"
	// ModeInstall adds the pinned flake attribute to the worker's own profile.
	ModeInstall Mode = "install"
)

// Runner executes one already-resolved executable with a fixed argv. It exists
// as a seam so tests can assert exactly what would run.
type Runner interface {
	Run(ctx context.Context, executable string, args ...string) error
}

// NixLookup resolves one executable for the worker's user.
type NixLookup func(name string) (string, error)

// EnsureRequest names what to build and, for an install, where.
type EnsureRequest struct {
	Mode       Mode
	Flake      Flake
	ProfileDir string
}

// Step records one command's outcome. It carries the argv, never output text,
// so a log line cannot leak a path or an environment value.
type Step struct {
	Executable string   `json:"executable"`
	Args       []string `json:"args"`
	OK         bool     `json:"ok"`
}

// Result is what ensure did, or refused to do.
type Result struct {
	Mode  Mode   `json:"mode"`
	Ref   string `json:"ref"`
	Attr  string `json:"attr"`
	Steps []Step `json:"steps"`
}

// systemProfileRoots are the profile locations that belong to a system-wide
// installation. Installing there is not something the worker's user may do, and
// this package will not ask anyone else to do it either.
var systemProfileRoots = []string{"/nix/var/nix/profiles", "/nix/profile"}

// effectiveUID and fileOwner are seams so a test can prove the root and
// ownership refusals without running anything as another user.
var (
	effectiveUID = os.Geteuid
	fileOwner    = ownerUID
)

// Ensure materializes the pinned flake for a host-mode session as the worker's
// user. It refuses an unpinned flake, a missing nix, root, and any step that
// would need elevated rights. It never runs anything except the pinned flake
// reference: the argv is assembled here and nothing from the manifest reaches
// the command line as free text.
func Ensure(ctx context.Context, request EnsureRequest, runner Runner, lookup NixLookup) (Result, error) {
	if effectiveUID() == 0 {
		return Result{}, ErrRootRequired
	}
	ref, attr, err := PinnedRef(request.Flake)
	if err != nil {
		return Result{}, err
	}
	if lookup == nil {
		lookup = func(string) (string, error) { return LookNix() }
	}
	executable, err := lookup("nix")
	if err != nil || executable == "" {
		return Result{}, fmt.Errorf("%w: %v", ErrNixUnavailable, err)
	}
	if runner == nil {
		runner = NativeRunner{}
	}
	if err := validateMode(request); err != nil {
		return Result{}, err
	}
	args := []string{}
	switch request.Mode {
	case ModeBuild:
		args = append(args, "build", "--no-link", ref+"#"+attr)
	case ModeInstall:
		args = append(args, "profile", "install", "--profile", request.ProfileDir, ref+"#"+attr)
	default:
		return Result{}, fmt.Errorf("%w: unknown mode %q", ErrManifest, request.Mode)
	}
	result := Result{Mode: request.Mode, Ref: ref, Attr: attr, Steps: []Step{}}
	step := Step{Executable: executable, Args: args}
	if err := runner.Run(ctx, executable, args...); err != nil {
		step.OK = false
		result.Steps = append(result.Steps, step)
		return result, err
	}
	step.OK = true
	result.Steps = append(result.Steps, step)
	return result, nil
}

func validateMode(request EnsureRequest) error {
	if request.Mode != ModeInstall {
		return nil
	}
	profile := strings.TrimSpace(request.ProfileDir)
	if profile == "" || !filepath.IsAbs(profile) {
		return fmt.Errorf("%w: an install needs an explicit profile directory owned by this user", ErrRootRequired)
	}
	clean := filepath.Clean(profile)
	for _, root := range systemProfileRoots {
		if clean == root || strings.HasPrefix(clean, root+string(os.PathSeparator)) {
			return fmt.Errorf("%w: %s is a system profile location", ErrRootRequired, root)
		}
	}
	// Refuse a symlink at the profile itself, and inspect the nearest path that
	// actually exists so a not-yet-created profile is judged by its parent.
	target, err := nearestExistingPath(clean)
	if err != nil {
		return fmt.Errorf("%w: cannot inspect the install profile", ErrRootRequired)
	}
	info, err := os.Lstat(target)
	if err != nil {
		return fmt.Errorf("%w: cannot inspect the install profile", ErrRootRequired)
	}
	uid, ok := fileOwner(info)
	if !ok || int(uid) != effectiveUID() {
		return fmt.Errorf("%w: the install profile is not owned by this user", ErrRootRequired)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		// After the first install, a nix profile is a symlink to its own
		// generation link (<name>-<N>-link) in the same directory. Accept only
		// that shape, owned by this user, so a re-run of the same install works;
		// refuse every other symlink.
		if target != clean || !userGenerationLink(clean) {
			return fmt.Errorf("%w: the install profile is a symlink", ErrRootRequired)
		}
	}
	// A profile created under a symlinked parent must still not resolve into a
	// system profile location.
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return fmt.Errorf("%w: cannot resolve the install profile", ErrRootRequired)
	}
	for _, root := range systemProfileRoots {
		if resolved == root || strings.HasPrefix(resolved, root+string(os.PathSeparator)) {
			return fmt.Errorf("%w: %s is a system profile location", ErrRootRequired, root)
		}
	}
	return nil
}

// userGenerationLink reports whether the symlink at profile points at a nix
// generation link of the same profile (<name>-<N>-link) in the profile's own
// directory, and that generation link is owned by this user.
func userGenerationLink(profile string) bool {
	dest, err := os.Readlink(profile)
	if err != nil {
		return false
	}
	dir := filepath.Dir(profile)
	if !filepath.IsAbs(dest) {
		dest = filepath.Join(dir, dest)
	}
	dest = filepath.Clean(dest)
	if filepath.Dir(dest) != dir {
		return false
	}
	prefix := filepath.Base(profile) + "-"
	rest, ok := strings.CutPrefix(filepath.Base(dest), prefix)
	if !ok {
		return false
	}
	generation, ok := strings.CutSuffix(rest, "-link")
	if !ok || generation == "" || strings.Trim(generation, "0123456789") != "" {
		return false
	}
	info, err := os.Lstat(dest)
	if err != nil {
		return false
	}
	uid, ok := fileOwner(info)
	return ok && int(uid) == effectiveUID()
}

// nearestExistingPath returns path or the closest ancestor that exists. Every
// component is inspected with Lstat by the caller, so a dangling symlink is
// still walked up and a symlink at the profile itself is seen, not followed.
func nearestExistingPath(path string) (string, error) {
	for {
		if _, err := os.Lstat(path); err == nil {
			return path, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(path)
		if parent == path {
			return "", os.ErrNotExist
		}
		path = parent
	}
}

// NativeRunner runs the resolved executable as the caller's user, with no shell
// in between and no inherited privilege change.
type NativeRunner struct{}

func (NativeRunner) Run(ctx context.Context, executable string, args ...string) error {
	resolved, err := trustedExecutable(executable)
	if err != nil {
		return fmt.Errorf("%w: untrusted nix executable", ErrNixUnavailable)
	}
	command := exec.CommandContext(ctx, resolved, args...)
	command.Dir = os.TempDir()
	command.Env = probeEnv(filepath.Dir(resolved))
	configureProbeCommand(command)
	// Both streams are drained and discarded: the outcome is the exit status,
	// and keeping build output would put node paths into the log.
	command.Stdout = discardWriter{}
	command.Stderr = discardWriter{}
	return command.Run()
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// LookNix resolves the nix executable visible to this user.
func LookNix() (string, error) {
	executable, err := exec.LookPath("nix")
	if err != nil {
		return "", err
	}
	return trustedExecutable(executable)
}
