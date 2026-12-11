package toolchain

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// ReasonToolchainUnsatisfied is the closed-vocabulary refusal reason a launch or
// move preflight reports when the manifest check fails.
const ReasonToolchainUnsatisfied = "toolchain_unsatisfied"

// Status is one tool's outcome, a closed vocabulary.
type Status string

const (
	StatusSatisfied       Status = "satisfied"
	StatusMissing         Status = "missing"
	StatusVersionMismatch Status = "wrong_version"
	StatusUnresolved      Status = "unresolved"
)

// ErrResolver reports a runtime the check could not observe at all. That is a
// refusal, never a pass.
var ErrResolver = errors.New("toolchain runtime observation failed")

// Finding is one tool's result. It carries the tool name, the constraint, the
// version found and a short closed reason; never a path or an environment value.
type Finding struct {
	Tool       string `json:"tool"`
	Constraint string `json:"constraint"`
	Status     Status `json:"status"`
	Found      string `json:"found,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// Report is the whole check: every tool, plus whether the runtime satisfies the
// manifest.
type Report struct {
	Runtime   string    `json:"runtime"`
	Satisfied bool      `json:"satisfied"`
	Findings  []Finding `json:"findings"`
}

// Diff returns only the unsatisfied findings, so a refusal shows what changed
// rather than repeating what already holds.
func (r Report) Diff() []Finding {
	diff := []Finding{}
	for _, finding := range r.Findings {
		if finding.Status != StatusSatisfied {
			diff = append(diff, finding)
		}
	}
	return diff
}

// Refusal renders the diff as one operator-facing message.
func (r Report) Refusal() string {
	parts := []string{}
	for _, finding := range r.Diff() {
		switch finding.Status {
		case StatusMissing:
			parts = append(parts, finding.Tool+": missing")
		case StatusVersionMismatch:
			parts = append(parts, fmt.Sprintf("%s: found %s, needs %s", finding.Tool, finding.Found, finding.Constraint))
		default:
			parts = append(parts, finding.Tool+": "+string(finding.Status))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return ReasonToolchainUnsatisfied + ": " + strings.Join(parts, ", ")
}

// Resolver observes one tool in a session's runtime. found=false means the tool
// is absent; err means the observation itself failed.
type Resolver interface {
	Runtime() string
	Resolve(ctx context.Context, tool string) (found bool, version string, err error)
}

// Check verifies every tool of a manifest against a runtime.
func Check(ctx context.Context, manifest *Manifest, resolver Resolver) (Report, error) {
	if manifest == nil {
		return Report{}, ErrManifest
	}
	if resolver == nil {
		return Report{}, ErrResolver
	}
	normalized := manifest.Normalize()
	if err := normalized.Validate(); err != nil {
		return Report{}, err
	}
	report := Report{Runtime: resolver.Runtime(), Satisfied: true, Findings: []Finding{}}
	for _, tool := range normalized.Tools {
		constraint, err := ParseConstraint(tool.Constraint)
		if err != nil {
			return Report{}, err
		}
		found, text, err := resolver.Resolve(ctx, tool.Name)
		finding := Finding{Tool: tool.Name, Constraint: constraint.String()}
		switch {
		case err != nil:
			return Report{}, fmt.Errorf("%w: %s", ErrResolver, tool.Name)
		case !found:
			finding.Status = StatusMissing
			finding.Reason = "not found in the session runtime"
		default:
			version, ok := ExtractVersion(text)
			if !ok {
				finding.Status = StatusUnresolved
				finding.Reason = "the tool reported no parsable version"
			} else {
				finding.Found = version.String()
				if constraint.Matches(version) {
					finding.Status = StatusSatisfied
				} else {
					finding.Status = StatusVersionMismatch
					finding.Reason = "version outside the declared constraint"
				}
			}
		}
		if finding.Status != StatusSatisfied {
			report.Satisfied = false
		}
		report.Findings = append(report.Findings, finding)
	}
	return report, nil
}

// HostResolver resolves tools on the worker's own PATH.
type HostResolver struct {
	path        []string
	lookPath    func(dirs []string, tool string) (string, error)
	run         func(ctx context.Context, executable string, args ...string) (string, error)
	versionArgs []string
	timeout     time.Duration
}

// HostResolverConfig are the optional seams. Every field may be nil; production
// leaves them nil and probes the real PATH.
type HostResolverConfig struct {
	PATH        []string
	LookPath    func(dirs []string, tool string) (string, error)
	Run         func(ctx context.Context, executable string, args ...string) (string, error)
	VersionArgs []string
	Timeout     time.Duration
}

func NewHostResolver(config HostResolverConfig) HostResolver {
	path := config.PATH
	if path == nil {
		path = filepathSplit(os.Getenv("PATH"))
	}
	lookPath := config.LookPath
	if lookPath == nil {
		lookPath = lookExecutable
	}
	run := config.Run
	args := config.VersionArgs
	if len(args) == 0 {
		args = []string{"--version"}
	}
	timeout := config.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if run == nil {
		probePath := strings.Join(path, string(os.PathListSeparator))
		run = func(ctx context.Context, executable string, args ...string) (string, error) {
			return runVersionProbe(ctx, timeout, probePath, executable, args...)
		}
	}
	return HostResolver{path: path, lookPath: lookPath, run: run, versionArgs: args, timeout: timeout}
}

func (r HostResolver) Runtime() string { return "host" }

func (r HostResolver) Resolve(ctx context.Context, tool string) (bool, string, error) {
	executable, err := r.lookPath(r.path, tool)
	if err != nil {
		return false, "", nil
	}
	output, err := r.run(ctx, executable, r.versionArgs...)
	if err != nil {
		return true, "", fmt.Errorf("%w: %s", ErrResolver, tool)
	}
	return true, output, nil
}

func filepathSplit(path string) []string {
	return strings.Split(path, string(os.PathListSeparator))
}

func lookExecutable(dirs []string, tool string) (string, error) {
	if !toolNamePattern.MatchString(tool) {
		return "", ErrManifest
	}
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, tool)
		resolved, err := trustedExecutable(candidate)
		if err != nil {
			continue
		}
		return resolved, nil
	}
	return "", exec.ErrNotFound
}

// trustedExecutable resolves one profile or alternatives chain before running
// it. Both the resolved executable and its directory must be trusted, as must
// every link and the directory from which that link could be replaced.
func trustedExecutable(candidate string) (string, error) {
	if !filepath.IsAbs(candidate) {
		return "", exec.ErrNotFound
	}
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil || !trustedPathEntry(resolved, false) || !trustedPathEntry(filepath.Dir(resolved), false) {
		return "", exec.ErrNotFound
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", exec.ErrNotFound
	}
	for path := string(os.PathSeparator); ; {
		rel, err := filepath.Rel(path, candidate)
		if err != nil || rel == "." {
			break
		}
		part := strings.Split(rel, string(os.PathSeparator))[0]
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil {
			return "", exec.ErrNotFound
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if !trustedPathEntry(path, true) || !trustedPathEntry(filepath.Dir(path), true) {
				return "", exec.ErrNotFound
			}
		}
		if path == candidate {
			break
		}
	}
	if !trustedPathEntry(filepath.Dir(candidate), true) {
		return "", exec.ErrNotFound
	}
	return resolved, nil
}

func trustedPathEntry(path string, allowSymlink bool) bool {
	info, err := os.Lstat(path)
	if err != nil || (info.Mode()&os.ModeSymlink != 0 && !allowSymlink) || (info.Mode()&os.ModeSymlink == 0 && info.Mode().Perm()&0o022 != 0) {
		return false
	}
	uid, ok := ownerUID(info)
	return ok && (uid == 0 || int(uid) == os.Geteuid())
}

// runVersionProbe runs one tool's own version banner as the caller's user. It
// never builds a shell command line: the executable and its fixed argument list
// are passed as argv.
func runVersionProbe(ctx context.Context, timeout time.Duration, probePath, executable string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(ctx, executable, args...)
	command.Dir = os.TempDir()
	command.Env = probeEnv(probePath)
	configureProbeCommand(command)
	var stdout, stderr boundedProbeOutput
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return "", err
	}
	return stdout.String() + stderr.String(), nil
}

const maxProbeOutput = 8 * 1024

// Keep Buffer as a named field: embedding it promotes ReadFrom, which io.Copy
// would call directly and bypass the Write limit.
type boundedProbeOutput struct{ buf bytes.Buffer }

func (b *boundedProbeOutput) String() string { return b.buf.String() }

func (b *boundedProbeOutput) Write(p []byte) (int, error) {
	n := len(p)
	if room := maxProbeOutput - b.buf.Len(); room > 0 {
		if room < len(p) {
			p = p[:room]
		}
		_, _ = b.buf.Write(p)
	}
	return n, nil
}

func probeEnv(path string) []string {
	home, err := platform.UserHomeDir()
	if err != nil {
		home = os.TempDir()
	}
	return []string{"PATH=" + path, "HOME=" + home, "LANG=C"}
}

// The image probe selects the same daemon/context as the session runner.
// Keep unrelated worker credentials out of the probe process.
func engineProbeEnv(path string) []string {
	env := probeEnv(path)
	for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "CONTAINER_HOST", "CONTAINERS_CONF", "XDG_RUNTIME_DIR"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// imageProbePIDsLimit bounds how many processes the probe container may create.
// A version banner needs one process; the cap keeps a hostile image from
// forking as the probing user.
const imageProbePIDsLimit = 64

// imageProbeArgs is the exact argv the probe runs: the engine's run command
// with every isolation flag the node's own session runner would apply. It is a
// separate function so a test can pin the argv without launching an engine.
func imageProbeArgs(tool, image string) []string {
	return []string{
		"run", "--rm",
		"--network", "none",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--read-only",
		"--pull", "never",
		"--pids-limit", strconv.Itoa(imageProbePIDsLimit),
		"--entrypoint", tool,
		image, "--version",
	}
}

// engineNotFound reports whether a probe failed because the image (or the
// requested entrypoint) does not exist. Docker and podman exit 127 for an
// executable they cannot find and 126 for one they cannot execute; for both the
// image simply does not carry a runnable tool, so that is a clean miss rather
// than an observation failure.
func engineNotFound(err error) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return false
	}
	code := exitErr.ExitCode()
	return code == 126 || code == 127
}

// ImageProbe resolves one tool inside a container image by asking the image to
// print its own version. binary is the container runtime executable the node
// already uses (resolved once by the caller, exactly as the session runner
// resolves it); nothing else can be executed.
func ImageProbe(binary string) ProbeFunc {
	return func(ctx context.Context, image string, tool string) (string, bool, error) {
		if !toolNamePattern.MatchString(tool) || image == "" {
			return "", false, ErrManifest
		}
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, binary, imageProbeArgs(tool, image)...)
		command.Dir = os.TempDir()
		command.Env = engineProbeEnv(filepath.Dir(command.Path))
		configureProbeCommand(command)
		var stdout, stderr boundedProbeOutput
		command.Stdout = &stdout
		command.Stderr = &stderr
		if err := command.Run(); err != nil {
			if engineNotFound(err) {
				return "", false, nil
			}
			return "", false, fmt.Errorf("%w: %s", ErrResolver, tool)
		}
		return stdout.String() + stderr.String(), true, nil
	}
}

// ProbeFunc observes a tool inside an image. Returning found=false is a clean
// "the image does not carry this tool"; an error means the probe failed.
type ProbeFunc func(ctx context.Context, image string, tool string) (string, bool, error)

// ImageResolver resolves tools against a container image. Manifest is the
// image's tool manifest when the node has one; Probe runs only for tools the
// manifest does not already answer.
type ImageResolver struct {
	image    string
	manifest map[string]string
	probe    ProbeFunc
}

type ImageResolverConfig struct {
	Image    string
	Manifest map[string]string
	Probe    ProbeFunc
}

func NewImageResolver(config ImageResolverConfig) ImageResolver {
	return ImageResolver{image: config.Image, manifest: config.Manifest, probe: config.Probe}
}

func (r ImageResolver) Runtime() string { return "image" }

func (r ImageResolver) Resolve(ctx context.Context, tool string) (bool, string, error) {
	if version, ok := r.manifest[tool]; ok {
		return true, version, nil
	}
	if r.probe == nil {
		return false, "", nil
	}
	version, found, err := r.probe(ctx, r.image, tool)
	return found, version, err
}
