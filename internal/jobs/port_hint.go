// internal/jobs/port_hint.go
//
// Host-port conflict attribution for the SERVICE_START compose path
// (aceteam-ai/citadel-cli#1782). The module-install path already names the
// container holding a fixed host port when `citadel module install` fails; a
// SERVICE_START that fails to publish the same port must give the same hint,
// because on a node with a hand-run copy of a stack the compose error alone
// ("address already in use") does not say what holds it.
package jobs

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
)

// composePortConflictHintFn is the seam for the #1782 hint (tests replace it).
var composePortConflictHintFn = composePortConflictHint

// serviceStartComposeFailure wraps a failed `compose up` output into the error
// the SERVICE_START handler reports, appending the #1782 port-owner hint when the
// failure is a host-port collision. The hint is advisory: it never replaces the
// engine's own error text.
func serviceStartComposeFailure(engineBin, output, configDir string, published ...catalog.PortSpec) error {
	err := fmt.Errorf("docker compose up failed: %s", strings.TrimSpace(output))
	if hint := composePortConflictHintFn(engineBin, output, configDir, published); hint != "" {
		return fmt.Errorf("%w\n%s", err, hint)
	}
	return err
}

// composePortConflictHint returns the port-owner hint for a failed compose-up
// output, or "" when the output is not a host-port collision (or no owning
// container can be identified). configDir is the node config dir containing
// citadel.yaml; its services/ subdir is where the managed compose files live.
// published is what the failing compose publishes: Docker's "Bind for" text names
// no protocol, so it is what tells a UDP conflict from a TCP one.
func composePortConflictHint(engineBin, output, configDir string, published []catalog.PortSpec) string {
	specs := catalog.HostPortSpecsInComposeErrorFor(output, published)
	if len(specs) == 0 {
		return ""
	}
	return catalog.PortConflictHintFor(specs, filepath.Join(configDir, "services"), engineBin)
}
