package declaredsession

import (
	"context"
	"errors"
	"os"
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

// sessionPath is the PATH a host-mode session would see: the declaration's
// prepended directories first, then this user's own PATH.
func sessionPath(declaration Declaration) []string {
	path := append([]string{}, declaration.PathPrepend...)
	return append(path, strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))...)
}

// ToolchainResolver builds the runtime observer for one declaration: the
// container image for a container session, this user's PATH for a host session.
func ToolchainResolver(declaration Declaration) (toolchain.Resolver, error) {
	if declaration.Toolchain == nil {
		return nil, ErrConfig
	}
	if !declaration.IsContainer() {
		return toolchain.NewHostResolver(toolchain.HostResolverConfig{PATH: sessionPath(declaration)}), nil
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
