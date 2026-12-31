// Package sandboxegress is the node-local filtering proxy for an agent task
// sandbox's outbound traffic (citadel-cli#2536). A sandbox may reach only the
// host names on its per-task allowlist, through CONNECT, and never an address
// that egresspolicy refuses (private, CGNAT and mesh, link-local, metadata,
// loopback, this machine's own networks). The proxy resolves names itself and
// dials the checked address, never the name, and records one Record per
// connection attempt, allowed or denied.
//
// Nothing wires it yet: the create job does not carry an allowlist until the
// platform task schema does, and a sandbox with no allowlist keeps network
// "none". See docs/sandbox-egress.md.
package sandboxegress

import (
	"errors"
	"net/netip"
	"sort"
	"strings"
)

// MaxAllowlistEntries bounds one task's allowlist.
const MaxAllowlistEntries = 64

// ErrInvalidAllowlist is returned for an allowlist ParseAllowlist refuses. It
// does not echo the entry.
var ErrInvalidAllowlist = errors.New("invalid sandbox egress allowlist")

// Allowlist is a parsed per-task allowlist. The zero value allows nothing.
//
// An entry is either an exact DNS name ("github.com") or a wildcard of the
// form "*.example.org", which matches every name strictly below example.org
// but not example.org itself. Address literals, ports, schemes and paths are
// refused: the policy is about names, and addresses are judged separately by
// egresspolicy after resolution.
type Allowlist struct {
	exact    map[string]struct{}
	suffixes []string // each begins with "."
}

// ParseAllowlist validates and normalizes entries. Names are lower-cased and a
// trailing dot is dropped. An empty list is valid and allows nothing.
func ParseAllowlist(entries []string) (Allowlist, error) {
	if len(entries) > MaxAllowlistEntries {
		return Allowlist{}, ErrInvalidAllowlist
	}
	a := Allowlist{exact: map[string]struct{}{}}
	seen := map[string]struct{}{}
	for _, e := range entries {
		e = strings.TrimSuffix(strings.ToLower(e), ".")
		wild := strings.HasPrefix(e, "*.")
		name := strings.TrimPrefix(e, "*.")
		if !validName(name) {
			return Allowlist{}, ErrInvalidAllowlist
		}
		if wild && !strings.Contains(name, ".") {
			// "*.com" would open a whole top-level domain.
			return Allowlist{}, ErrInvalidAllowlist
		}
		if _, dup := seen[e]; dup {
			continue
		}
		seen[e] = struct{}{}
		if wild {
			a.suffixes = append(a.suffixes, "."+name)
		} else {
			a.exact[name] = struct{}{}
		}
	}
	sort.Strings(a.suffixes)
	return a, nil
}

// Empty reports whether the allowlist admits no name.
func (a Allowlist) Empty() bool { return len(a.exact) == 0 && len(a.suffixes) == 0 }

// Allows reports whether host (a name, not an address) is on the list.
func (a Allowlist) Allows(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if !validName(host) {
		return false
	}
	if _, ok := a.exact[host]; ok {
		return true
	}
	for _, s := range a.suffixes {
		if strings.HasSuffix(host, s) && len(host) > len(s) {
			return true
		}
	}
	return false
}

// validName accepts a DNS host name of letters, digits and hyphens in labels of
// at most 63 bytes, at most 253 bytes in total, with at least one letter in the
// final label so that no numeric form of an address passes as a name.
func validName(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return false
	}
	labels := strings.Split(s, ".")
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	last := labels[len(labels)-1]
	for i := 0; i < len(last); i++ {
		if last[i] >= 'a' && last[i] <= 'z' {
			return true
		}
	}
	return false
}
