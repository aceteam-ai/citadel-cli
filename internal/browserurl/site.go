package browserurl

import (
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// SiteKey returns the site a browser URL belongs to, as "scheme://host", and
// false when the URL has no site an action could be approved for. It owns the
// node's half of the expected_site contract: the platform derives the same key
// from the page it approved and the node compares the two as strings, so the
// rules must stay equal on both sides.
//
//   - Only http and https, and the scheme is part of the key.
//   - A DNS name is reduced to its registrable domain using the public suffix
//     list including its private section (alice.github.io and bob.github.io
//     are two sites). A name below no listed suffix (printer.local) and a
//     single label name (router) are kept whole. A bare public suffix has no
//     key.
//   - An IP literal is the address itself, in every spelling a browser accepts:
//     an IPv4-mapped IPv6 address equals its IPv4 form, IPv6 is bracketed.
//   - The port is not part of a site, so the default port and any other port
//     are left out.
//   - A URL with user information, a backslash, whitespace or a control
//     character has no key.
//
// It makes no address policy decision: the platform refuses loopback and other
// addresses before it approves anything. The two public suffix list snapshots
// can differ; a difference makes the keys unequal, which refuses the action.
func SiteKey(raw string) (string, bool) {
	if strings.ContainsFunc(raw, func(r rune) bool {
		return r == '\\' || unicode.IsSpace(r) || unicode.IsControl(r)
	}) {
		return "", false
	}
	scheme, rest, ok := strings.Cut(raw, "://")
	scheme = strings.ToLower(scheme)
	if !ok || (scheme != "http" && scheme != "https") {
		return "", false
	}
	// Only the authority is parsed. url.Parse rejects paths a browser accepts,
	// such as one with a bare percent sign.
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	u, err := url.Parse(scheme + "://" + rest)
	if err != nil || u.User != nil {
		return "", false
	}
	host, ok := siteHost(strings.ToLower(u.Hostname()))
	if !ok {
		return "", false
	}
	return scheme + "://" + host, true
}

// ValidExpectedSite reports whether s is a key an expected_site may carry: a
// key exactly as SiteKey returns it, or the same key without its scheme.
func ValidExpectedSite(s string) bool {
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	key, ok := SiteKey(s)
	return ok && key == s
}

// OnSite reports whether pageURL is on the expected site. A key with a scheme
// must match the page's scheme; a key without one accepts http and https, which
// is what a platform grant that was given for a bare site covers. A page with
// no key is on no site.
func OnSite(pageURL, expected string) bool {
	key, ok := SiteKey(pageURL)
	if !ok || !ValidExpectedSite(expected) {
		return false
	}
	if !strings.Contains(expected, "://") {
		_, key, _ = strings.Cut(key, "://")
	}
	return key == expected
}

func siteHost(host string) (string, bool) {
	if addr, ok := ParseBrowserHost(host); ok {
		if addr = addr.Unmap(); addr.Is6() {
			return "[" + addr.String() + "]", true
		}
		return addr.String(), true
	}
	host, err := idna.Lookup.ToASCII(strings.TrimRight(host, "."))
	if err != nil || host == "" || len(host) > 253 || LooksNumericHost(host) {
		return "", false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return "", false
		}
	}
	if !strings.Contains(host, ".") {
		return host, true
	}
	// PublicSuffix falls back to the last label for a name below no listed
	// suffix; that fallback is the only unlisted result without a dot.
	if suffix, icann := publicsuffix.PublicSuffix(host); !icann && !strings.Contains(suffix, ".") {
		return host, true
	}
	domain, err := publicsuffix.EffectiveTLDPlusOne(host)
	return domain, err == nil
}
