package computeruse

// The per-run container for the upstream agent image (design section 3,
// option C). Nothing here execs docker or podman directly: every engine call is
// built by catalog.ContainerRuntime and run through Engine.Exec, so tests read
// the argv and the CI seam guard stays satisfied.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
)

// PinnedAgentImage is the digest-pinned upstream agent image
// (repository@sha256:...). It stays empty until a release pins one, so every run
// is refused today, the same posture as localFlowPinnedImage.
const PinnedAgentImage = ""

const (
	// The image runs as this user (NVIDIA/NOCA agent/Dockerfile at commit
	// 0807956d: uid 10001, state dir /var/lib/noca owned by it, entrypoint noca-agent).
	agentUID       = 10001
	AgentStateDir  = "/var/lib/noca"
	AgentConfigDir = "/etc/noca"
	AgentConfigEnv = "NOCA_AGENT_CONFIG" // selects the config file (agent/docs/configuration.md)

	LabelRuntime = "aceteam.computer-use"
	LabelRun     = "aceteam.computer-use.run"
	LabelOwner   = "aceteam.computer-use.owner"

	defaultCPUs   = "2"
	defaultMemory = "2g"
	defaultPids   = 512
)

// RunControllers are the limits the run argv sets, which the runtime must be
// able to enforce (rootless Podman needs cgroup delegation) before anything starts.
var RunControllers = []string{"cpu", "memory", "pids"}

var (
	// ErrImageNotPinned refuses a run whose image is empty or not name@sha256:digest.
	ErrImageNotPinned = errors.New("computer-use agent image is not pinned by digest: the run is refused")
	// ErrRunSpec is any other unusable run spec.
	ErrRunSpec = errors.New("computer-use run spec refused")
	// ErrBridgeUnreachable means the per-run network gave no address the node
	// could listen on. The run is refused on that runtime; it is never replaced
	// by host networking, loopback or a wider bind.
	ErrBridgeUnreachable = errors.New("computer-use bridge address unavailable: the run is refused on this runtime")

	runIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,47}$`)
	ownerRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	imageRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*(:[A-Za-z0-9._-]+)?@sha256:[0-9a-f]{64}$`)
	limitRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?[kmg]?$`)
)

// RunSpec is one run's container. Stand-in credentials are not part of it.
type RunSpec struct {
	RunID string
	// Owner labels everything this run creates so a sweep touches only this
	// node worker's objects.
	Owner string
	// Image defaults to PinnedAgentImage.
	Image string
	// ConfigDir is an existing absolute host directory holding the rendered
	// agent.toml (see WriteAgentConfig); it is mounted read-only.
	ConfigDir string
	// Command is what follows the image: the agent subcommand and its flags.
	Command      []string
	CPUs, Memory string
	Pids         int
}

func (s RunSpec) NetworkName() string   { return "aceteam-cu-net-" + s.RunID }
func (s RunSpec) VolumeName() string    { return "aceteam-cu-state-" + s.RunID }
func (s RunSpec) ContainerName() string { return "aceteam-cu-run-" + s.RunID }

func (s RunSpec) image() string {
	if s.Image != "" {
		return s.Image
	}
	return PinnedAgentImage
}

// Validate refuses the image first: an unpinned run must fail before any engine call.
func (s RunSpec) Validate() error {
	if !imageRe.MatchString(s.image()) {
		return ErrImageNotPinned
	}
	switch {
	case !runIDRe.MatchString(s.RunID), !ownerRe.MatchString(s.Owner):
		return ErrRunSpec
	case s.ConfigDir == "" || !strings.HasPrefix(s.ConfigDir, "/") || strings.ContainsAny(s.ConfigDir, ",\n\r\x00\"") || s.ConfigDir == "/":
		return ErrRunSpec
	case s.CPUs != "" && !limitRe.MatchString(s.CPUs), s.Memory != "" && !limitRe.MatchString(s.Memory), s.Pids < 0:
		return ErrRunSpec
	}
	for _, a := range s.Command {
		if strings.ContainsRune(a, 0) {
			return ErrRunSpec
		}
	}
	return nil
}

func (s RunSpec) labels() []string {
	return []string{"--label", LabelRuntime + "=1", "--label", LabelRun + "=" + s.RunID, "--label", LabelOwner + "=" + s.Owner}
}

// NetworkCreateArgs creates the per-run network. --internal gives it no route
// out; the node's broker is its only peer.
func (s RunSpec) NetworkCreateArgs() []string {
	return append(append([]string{"network", "create", "--internal", "--driver", "bridge"}, s.labels()...), s.NetworkName())
}

// VolumeCreateArgs creates the run's task-state volume, mounted at AgentStateDir.
func (s RunSpec) VolumeCreateArgs() []string {
	return append(append([]string{"volume", "create"}, s.labels()...), s.VolumeName())
}

// RunArgs is the argv after the engine binary. No port is published and no
// credential is in it: the stand-ins live only in the read-only config file. The
// engine's default seccomp profile is kept because the agent's own command guard
// installs a libseccomp filter when OPENSHELL is unset (agent/src/noca_agent/_write_guard.py).
func (s RunSpec) RunArgs() ([]string, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	def := func(v, d string) string {
		if v == "" {
			return d
		}
		return v
	}
	pids := s.Pids
	if pids == 0 {
		pids = defaultPids
	}
	args := []string{
		"run", "-d", "--name", s.ContainerName(), "--restart", "no",
		"--pull", "never", // the image is pinned by digest; never fetch another
		"--network", s.NetworkName(),
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges",
		"--read-only", "--user", fmt.Sprintf("%d:%d", agentUID, agentUID),
		"--cpus", def(s.CPUs, defaultCPUs), "--memory", def(s.Memory, defaultMemory),
		"--pids-limit", strconv.Itoa(pids),
		"--tmpfs", "/tmp:rw,size=256m,mode=1777",
		"--tmpfs", fmt.Sprintf("/home/agent:rw,size=64m,mode=0700,uid=%d,gid=%d", agentUID, agentUID),
		"--mount", "type=volume,source=" + s.VolumeName() + ",target=" + AgentStateDir,
		"--mount", "type=bind,source=" + s.ConfigDir + ",target=" + AgentConfigDir + ",readonly",
		"-e", AgentConfigEnv + "=" + AgentConfigDir + "/" + ConfigFileName,
	}
	args = append(args, s.labels()...)
	args = append(args, s.image())
	return append(args, s.Command...), nil
}

// Engine runs the spec's argv through the container runtime seam.
type Engine struct {
	RT   catalog.ContainerRuntime
	Exec func(*exec.Cmd) ([]byte, error) // nil runs the command and returns its combined output
	// Preflight proves the limits are enforceable; nil uses the runtime's own
	// check (rootless Podman needs cgroup delegation). A seam for tests.
	Preflight func(controllers ...string) error
}

func (e Engine) call(ctx context.Context, args ...string) (string, error) {
	cmd := e.RT.EngineCommandContext(ctx, args...)
	run := e.Exec
	if run == nil {
		run = func(c *exec.Cmd) ([]byte, error) { return c.CombinedOutput() }
	}
	out, err := run(cmd)
	return strings.TrimSpace(string(out)), err
}

// Prepare checks the image and the limit controllers, then creates the per-run
// network fresh ("already exists" is a failure, never reused) and returns its
// gateway address, where the broker must listen. On any failure after the
// network exists it is removed again.
func (e Engine) Prepare(ctx context.Context, s RunSpec) (netip.Addr, error) {
	if err := s.Validate(); err != nil {
		return netip.Addr{}, err
	}
	preflight := e.Preflight
	if preflight == nil {
		preflight = e.RT.PreflightLimitControllers
	}
	if err := preflight(RunControllers...); err != nil {
		return netip.Addr{}, fmt.Errorf("%w: %v", ErrRunSpec, err)
	}
	if _, err := e.call(ctx, s.NetworkCreateArgs()...); err != nil {
		return netip.Addr{}, fmt.Errorf("%w: create network", ErrRunSpec)
	}
	format := "{{range .IPAM.Config}}{{.Gateway}} {{end}}"
	if e.RT.IsPodman() {
		format = "{{range .Subnets}}{{.Gateway}} {{end}}"
	}
	out, err := e.call(ctx, "network", "inspect", "--format", format, s.NetworkName())
	if err == nil {
		var addr netip.Addr
		if addr, err = parseBridgeGateway(out); err == nil {
			return addr, nil
		}
	}
	_ = e.removeNetwork(ctx, s)
	return netip.Addr{}, ErrBridgeUnreachable
}

// parseBridgeGateway takes the first private IPv4 address in the inspect output.
func parseBridgeGateway(out string) (netip.Addr, error) {
	for _, f := range strings.Fields(out) {
		if a, err := netip.ParseAddr(f); err == nil && bridgeAddrOK(a) {
			return a, nil
		}
	}
	return netip.Addr{}, ErrBridgeUnreachable
}

func bridgeAddrOK(a netip.Addr) bool {
	return a.Is4() && a.IsPrivate() && !a.IsUnspecified() && !a.IsLoopback()
}

// ListenBridge binds the broker on the per-run bridge address, an ephemeral
// port. A bind failure (rootless Podman keeps its bridge outside the host
// network namespace) refuses the run; no other address is tried.
func ListenBridge(addr netip.Addr) (net.Listener, error) {
	if !bridgeAddrOK(addr) {
		return nil, ErrBridgeUnreachable
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(addr.String(), "0"))
	if err != nil {
		return nil, ErrBridgeUnreachable
	}
	return ln, nil
}

// BrokerHandler is the one handler behind the bridge listener: /v1/ goes to the
// model face and everything else to the controller face, each of which checks
// its own stand-in credential and refuses what it does not serve.
func BrokerHandler(model, controller http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			model.ServeHTTP(w, r)
			return
		}
		controller.ServeHTTP(w, r)
	})
}

// Start creates the state volume and starts the container, returning its id. A
// failure removes the volume this call made and any container it named.
func (e Engine) Start(ctx context.Context, s RunSpec) (string, error) {
	args, err := s.RunArgs()
	if err != nil {
		return "", err
	}
	if _, err := e.call(ctx, s.VolumeCreateArgs()...); err != nil {
		return "", fmt.Errorf("%w: create state volume", ErrRunSpec)
	}
	id, err := e.call(ctx, args...)
	if err != nil || id == "" {
		_, _ = e.call(ctx, "rm", "-f", s.ContainerName())
		_, _ = e.call(ctx, "volume", "rm", s.VolumeName())
		return "", fmt.Errorf("%w: start container", ErrRunSpec)
	}
	return id, nil
}

// Teardown removes the container and network. The state volume is kept unless
// removeVolume is set: task state outlives a run until retention sweeps it.
func (e Engine) Teardown(ctx context.Context, s RunSpec, removeVolume bool) error {
	_, err1 := e.call(ctx, "rm", "-f", s.ContainerName())
	err2 := e.removeNetwork(ctx, s)
	var err3 error
	if removeVolume {
		_, err3 = e.call(ctx, "volume", "rm", s.VolumeName())
	}
	return errors.Join(err1, err2, err3)
}

func (e Engine) removeNetwork(ctx context.Context, s RunSpec) error {
	_, err := e.call(ctx, "network", "rm", s.NetworkName())
	return err
}

// WriteAgentConfig puts data in <parent>/cfg/agent.toml for the read-only mount
// and returns that directory. The parent must be an existing owner-only
// directory, so the readable file (the container user is not the node's) is
// reachable only through it; the file is created exclusively.
func WriteAgentConfig(parent string, data []byte) (string, error) {
	info, err := os.Lstat(parent)
	if err != nil || !info.IsDir() || checkPrivate(info) != nil {
		return "", ErrRunSpec
	}
	dir := parent + string(os.PathSeparator) + "cfg"
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", ErrRunSpec
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return "", ErrRunSpec
	}
	f, err := os.OpenFile(dir+string(os.PathSeparator)+ConfigFileName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return "", ErrRunSpec
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return "", ErrRunSpec
	}
	if err := f.Close(); err != nil {
		return "", ErrRunSpec
	}
	return dir, nil
}
