package browserurl

import (
	"net/netip"

	"github.com/aceteam-ai/citadel-cli/internal/egresspolicy"
)

// OnLinkRoutes lists the directly connected routes of this machine.
// egresspolicy owns the type and the per-OS readers.
type OnLinkRoutes = egresspolicy.OnLinkRoutes

// DefaultInterfacePrefixes is this machine's interface addresses with their
// masks plus its directly connected routes (egresspolicy.DefaultInterfacePrefixes).
func DefaultInterfacePrefixes() ([]netip.Prefix, error) {
	return egresspolicy.DefaultInterfacePrefixes()
}
