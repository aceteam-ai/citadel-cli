package browserurl

import "github.com/aceteam-ai/citadel-cli/internal/egresspolicy"

// InterfacePrefixes lists this machine's own addresses and on-link prefixes.
// egresspolicy owns the type and the OwnNet check that consumes it.
type InterfacePrefixes = egresspolicy.InterfacePrefixes
