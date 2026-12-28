package browsersteps

import (
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// Allowlist is the set of hosts a run may reach. An entry admits itself and
// every name below it. It is fixed per template version and never read from
// the step list, so a step list cannot widen it.
type Allowlist struct {
	hosts []string
}

// V1Hosts is the egress allowlist of browser-steps v1.
var V1Hosts = []string{"aceteam.ai"}

var hostnameIDNA = idna.New(idna.MapForLookup(), idna.StrictDomainName(true))

// NewAllowlist validates entries: each must be a lowercase DNS name with at
// least two labels, not an IP address and not a bare public suffix.
func NewAllowlist(hosts ...string) (Allowlist, error) {
	if len(hosts) == 0 {
		return Allowlist{}, fmt.Errorf("allowlist is empty")
	}
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		ascii, ok := normalHost(h)
		if !ok || ascii != h || !strings.Contains(h, ".") {
			return Allowlist{}, fmt.Errorf("allowlist entry %q is not a lowercase DNS name", h)
		}
		if suffix, _ := publicsuffix.PublicSuffix(h); suffix == h {
			return Allowlist{}, fmt.Errorf("allowlist entry %q is a public suffix", h)
		}
		out = append(out, h)
	}
	return Allowlist{hosts: out}, nil
}

// V1Allowlist returns the allowlist of browser-steps v1.
func V1Allowlist() Allowlist {
	a, err := NewAllowlist(V1Hosts...)
	if err != nil {
		panic(err)
	}
	return a
}

// Permits reports whether a navigation to raw is allowed: https only, no user
// information, the default port, and a host on the allowlist. It is the static
// check on goto steps; the runner's egress proxy must apply PermitsHost to
// every request, since a page can redirect or load from elsewhere.
func (a Allowlist) Permits(raw string) bool {
	if strings.ContainsFunc(raw, func(r rune) bool {
		return r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" {
		return false
	}
	if strings.ContainsAny(u.Host, "[]") {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	return a.PermitsHost(u.Hostname())
}

// PermitsHost reports whether host is an allowlisted name or below one. IP
// literals and every numeric spelling a browser reads as an address are
// refused.
func (a Allowlist) PermitsHost(host string) bool {
	h, ok := normalHost(host)
	if !ok {
		return false
	}
	for _, entry := range a.hosts {
		if h == entry || strings.HasSuffix(h, "."+entry) {
			return true
		}
	}
	return false
}

func normalHost(host string) (string, bool) {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" {
		return "", false
	}
	if _, isAddr := browserurl.ParseBrowserHost(host); isAddr || browserurl.LooksNumericHost(host) {
		return "", false
	}
	ascii, err := hostnameIDNA.ToASCII(host)
	if err != nil || ascii == "" || len(ascii) > 253 {
		return "", false
	}
	if _, isAddr := browserurl.ParseBrowserHost(ascii); isAddr || browserurl.LooksNumericHost(ascii) {
		return "", false
	}
	for _, label := range strings.Split(ascii, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return "", false
			}
		}
	}
	return ascii, true
}
