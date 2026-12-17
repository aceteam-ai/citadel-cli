package declaredsession

import (
	"context"
	"errors"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/toolchain"
)

// ErrToolchainUnsatisfied reports a declaration whose toolchain manifest the
// node's runtime does not satisfy. The report carries the diff, never a path or
// an environment value.
var ErrToolchainUnsatisfied = errors.New("declared session toolchain is unsatisfied")

// ErrToolchainUnobserved reports a runtime the check could not observe. It is a
// refusal, never a pass.
var ErrToolchainUnobserved = errors.New("declared session toolchain could not be observed")

// selectContainerRuntime is the same seam the container-session runner uses:
// cmd/container_sessions.go passes catalog.SelectContainerRuntime into
// containersession.Runner.RT. Routing the probe through it means a toolchain
// check uses the engine (and the CITADEL_CONTAINER_RUNTIME override) the node
// itself selected, instead of guessing from PATH a possibly different binary.
var selectContainerRuntime = catalog.SelectContainerRuntime

// The holder is launched with this PATH, so host probes must use the same base.
const holderBasePATH = "/usr/local/bin:/usr/bin:/bin"

// containerRuntimeBinary resolves the container runtime this node already uses,
// so a container session's tool probe runs through the same engine as the
// session itself.
func containerRuntimeBinary() (string, error) {
	binary := strings.TrimSpace(selectContainerRuntime().EngineBin)
	if binary == "" {
		return "", errors.New("no container runtime is available to this user")
	}
	return binary, nil
}

// sessionPath follows BuildSpawn's home expansion and essential PATH selection.
// It refuses any relative path so a probe never stats one executable and runs
// another from its temporary working directory.
func sessionPath(declaration Declaration) ([]string, error) {
	owner, err := user.Current()
	if err != nil || owner.HomeDir == "" {
		return nil, ErrConfig
	}
	path := make([]string, 0, len(declaration.PathPrepend)+8)
	for _, entry := range declaration.PathPrepend {
		path = append(path, expandHome(entry, owner.HomeDir))
	}
	path = append(path, filepath.SplitList(holderBasePATH)...)
	for _, entry := range path {
		if !filepath.IsAbs(entry) {
			return nil, ErrConfig
		}
	}
	return path, nil
}

// ToolchainResolver builds the runtime observer for one declaration: the
// container image for a container session, this user's PATH for a host session.
func ToolchainResolver(declaration Declaration) (toolchain.Resolver, error) {
	if declaration.Toolchain == nil {
		return nil, ErrConfig
	}
	if !declaration.IsContainer() {
		path, err := sessionPath(declaration)
		if err != nil {
			return nil, err
		}
		return toolchain.NewHostResolver(toolchain.HostResolverConfig{PATH: path}), nil
	}
	if declaration.Runtime == nil {
		return nil, ErrConfig
	}
	binary, err := containerRuntimeBinary()
	if err != nil {
		return nil, err
	}
	return toolchain.NewImageResolver(toolchain.ImageResolverConfig{
		Image: declaration.Runtime.Image,
		Probe: toolchain.ImageProbe(binary),
	}), nil
}

// CheckToolchain verifies one declaration's manifest against its runtime.
func CheckToolchain(ctx context.Context, declaration Declaration) (toolchain.Report, error) {
	if declaration.Toolchain == nil {
		return toolchain.Report{}, ErrConfig
	}
	resolver, err := ToolchainResolver(declaration)
	if err != nil {
		return toolchain.Report{}, err
	}
	report, err := toolchain.Check(ctx, declaration.Toolchain, resolver)
	if err != nil {
		return report, err
	}
	if !report.Satisfied {
		return report, ErrToolchainUnsatisfied
	}
	return report, nil
}
