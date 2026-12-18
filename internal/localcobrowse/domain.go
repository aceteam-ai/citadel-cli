package localcobrowse

import (
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// UnknownDomain is the grant key for a page whose address cannot be scoped: no
// host, a non-web scheme, or a numeric host a browser might read as an address.
// It can never be approved (ApproveDomain refuses it) and a write there is
// refused outright, so nothing is granted for a page we cannot name.
const UnknownDomain = browserurl.UnknownDomain

// nonWebDomain reports whether a grant scope must not record an owner-wide
// deny (citadel-cli#2070). The unknown-page key can never be approved, and
// about:blank is its own scope rather than a web host, so denying either
// would block that scope for every session until the cooldown ends. An IPv6
// or loopback host is still a web page and binds normally.
func nonWebDomain(domain string) bool {
	return domain == UnknownDomain || strings.EqualFold(domain, "about:blank")
}

// RegistrableDomain returns the grant scope for a URL (aceteam#13687 D3): the
// registrable domain from the public suffix list (so shop.example.com and
// www.example.com share a grant, while a.github.io and b.github.io do not).
// It reads the host the way a browser and URLPolicy do: userinfo and port are
// ignored, a trailing dot and case are dropped, IDN is converted to ASCII, and
// IPv4 in decimal, octal or hex forms and IPv6 become their canonical address
// (an IP or a single-label host is its own scope). about:blank is its own
// scope. Anything else returns UnknownDomain, never "".
func RegistrableDomain(raw string) string {
	return browserurl.RegistrableDomain(raw)
}
