package browserurl

import (
	"net/url"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// UnknownDomain is a page address that cannot be scoped to a web grant.
const UnknownDomain = "(unknown page)"

// RegistrableDomain returns a web grant scope using the public suffix list.
// Numeric browser host forms are normalized before their scope is compared.
func RegistrableDomain(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.EqualFold(raw, "about:blank") {
		return "about:blank"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return UnknownDomain
	}
	if s := strings.ToLower(u.Scheme); s != "http" && s != "https" {
		return UnknownDomain
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return UnknownDomain
	}
	if addr, ok := ParseBrowserHost(host); ok {
		return addr.Unmap().String()
	}
	if LooksNumericHost(host) {
		return UnknownDomain
	}
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	} else {
		return UnknownDomain
	}
	d, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return host
	}
	return d
}
