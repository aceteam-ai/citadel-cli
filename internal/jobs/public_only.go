package jobs

import (
	"net/netip"
	"sync"

	"github.com/aceteam-ai/citadel-cli/internal/egresspolicy"
)

// The node's public-only setting (permissions cobrowse_public_only,
// citadel-cli#1881) also covers the job types that make outbound requests on
// a caller's behalf: HTTP_PROXY and WEB_FETCH. While it is on, both refuse
// every destination that is not a public internet address, or that is this
// machine's own or on one of its directly attached networks, whatever the
// payload asks for (allow_private, an allowlisted local port).
//
// cmd installs the source (SetNodePublicOnlySource) and the handlers read it
// once per job, so turning the setting on takes effect at the next job. A nil
// source keeps today's behavior.
var (
	nodePublicOnlyMu  sync.Mutex
	nodePublicOnlySrc func() bool
)

// SetNodePublicOnlySource installs the node's public-only source for
// HTTP_PROXY and WEB_FETCH.
func SetNodePublicOnlySource(f func() bool) {
	nodePublicOnlyMu.Lock()
	nodePublicOnlySrc = f
	nodePublicOnlyMu.Unlock()
}

// nodePublicOnly reports the node source's current answer (false when none
// is installed).
func nodePublicOnly() bool {
	nodePublicOnlyMu.Lock()
	f := nodePublicOnlySrc
	nodePublicOnlyMu.Unlock()
	return f != nil && f()
}

// publicOnlyPolicy is the shared check, the same list the co-browse egress
// guard uses. It caches this machine's interface prefixes for a short time and
// refuses everything when they cannot be read. Public IPv6 is admitted: these
// jobs dial the destination themselves, unlike the VM slot network.
var (
	publicOnlyPolicyOnce sync.Once
	publicOnlyPolicyVal  *egresspolicy.Policy
)

func publicOnlyPolicy() *egresspolicy.Policy {
	publicOnlyPolicyOnce.Do(func() {
		publicOnlyPolicyVal = egresspolicy.New(egresspolicy.Options{AllowIPv6: true})
	})
	return publicOnlyPolicyVal
}

// publicOnlyFor returns the policy a job runs under: nil when the setting is
// off. override is a handler's test seam; nil reads the node source.
func publicOnlyFor(override func() bool) *egresspolicy.Policy {
	src := override
	if src == nil {
		src = nodePublicOnly
	}
	if !src() {
		return nil
	}
	return publicOnlyPolicy()
}

// publicOnlyRefuses reports whether the public-only policy p refuses ip. A
// nil p means the setting is off and nothing is refused here.
func publicOnlyRefuses(p *egresspolicy.Policy, ip netip.Addr) bool {
	if p == nil {
		return false
	}
	return p.Check(ip.Unmap()) != nil
}
