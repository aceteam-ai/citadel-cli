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

// Ensure materializes the pinned flake for a host-mode session as the worker's
// user. It refuses an unpinned flake, a missing nix, and any step that would
// need elevated rights. It never runs anything except the pinned flake
// reference: the argv is assembled here and nothing from the manifest reaches
// the command line as free text.
func Ensure(ctx context.Context, request EnsureRequest, runner Runner, lookup NixLookup) (Result, error) {
	ref, attr, err := PinnedRef(request.Flake)
	if err != nil {
		return Result{}, err
	}
	if lookup == nil {
		lookup = exec.LookPath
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
	return nil
}

// NativeRunner runs the resolved executable as the caller's user, with no shell
// in between and no inherited privilege change.
type NativeRunner struct{}

func (NativeRunner) Run(ctx context.Context, executable string, args ...string) error {
	command := exec.CommandContext(ctx, executable, args...)
	command.Dir = os.TempDir()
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
	return executable, nil
}
