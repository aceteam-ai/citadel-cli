package egresspolicy

import (
	"errors"
	"net/netip"
)

// ErrDenied is returned for a destination the policy refuses. It names no
// address, so a caller may report it without disclosing this machine's own
// addresses or networks.
var ErrDenied = errors.New("destination denied by egress policy")

// Options configures New.
type Options struct {
	// Interfaces lists this machine's interface addresses and on-link
	// prefixes. Nil reads the machine's own (DefaultInterfacePrefixes).
	Interfaces InterfacePrefixes
	// AllowIPv6 admits public IPv6 destinations. The VM slot network keeps it
	// false: it offers its guest no IPv6, so any IPv6 destination (IPv4-mapped
	// forms included) is refused rather than reasoned about.
	AllowIPv6 bool
}

// Policy is the pre-dial egress check: a forwarder calls Check on the exact
// address it is about to dial (never on a name), and FilterAnswers on every
// DNS answer it relays, so an internal name resolves to nothing and DNS
// rebinding has nothing to rebind to.
type Policy struct {
	own       *OwnNet
	allowIPv6 bool
}

// New returns a Policy.
func New(o Options) *Policy {
	return &Policy{own: NewOwnNet(o.Interfaces), allowIPv6: o.AllowIPv6}
}

// Check returns ErrDenied unless a is a public internet address that is not
// this machine's own and not on one of its directly attached networks. When
// the interface list cannot be read it denies (OwnNet fails closed).
func (p *Policy) Check(a netip.Addr) error {
	if p == nil || p.own == nil || !a.IsValid() {
		return ErrDenied
	}
	a = a.WithZone("")
	if !a.Is4() && !p.allowIPv6 {
		return ErrDenied
	}
	if BlockedAddr(a) || p.own.Contains(a) {
		return ErrDenied
	}
	return nil
}

// CheckAddrPort is Check plus a refusal of port 0, which no real service
// listens on and some stacks treat as a wildcard.
func (p *Policy) CheckAddrPort(ap netip.AddrPort) error {
	if ap.Port() == 0 {
		return ErrDenied
	}
	return p.Check(ap.Addr())
}

// FilterAnswers returns the addresses Check admits, in their original order.
// It never returns the input slice itself.
func (p *Policy) FilterAnswers(addrs []netip.Addr) []netip.Addr {
	out := make([]netip.Addr, 0, len(addrs))
	for _, a := range addrs {
		if p.Check(a) == nil {
			out = append(out, a.WithZone(""))
		}
	}
	return out
}
