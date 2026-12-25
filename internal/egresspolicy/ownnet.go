package egresspolicy

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

// InterfacePrefixes lists this machine's own addresses and on-link prefixes:
// interface addresses with their masks, plus directly connected routes
// (DefaultInterfacePrefixes).
type InterfacePrefixes func() ([]netip.Prefix, error)

// interfaceAddrPrefixes reads the interface addresses with their masks.
func interfaceAddrPrefixes() ([]netip.Prefix, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]netip.Prefix, 0, len(addrs))
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip, ok := netip.AddrFromSlice(n.IP)
		if !ok {
			continue
		}
		ones, size := n.Mask.Size()
		ip = ip.Unmap()
		if ip.Is4() && size == 128 {
			ones -= 96
		}
		if p := netip.PrefixFrom(ip, ones); p.IsValid() {
			out = append(out, p)
		}
	}
	return out, nil
}

// ownNetTTL bounds how stale the interface list may be: SLAAC temporary
// IPv6 addresses rotate, and a laptop changes networks.
const ownNetTTL = 30 * time.Second

// Shortest on-link prefixes treated as this machine's own network. A shorter
// one (a VPN route covering a large share of the internet) still blocks the
// interface address itself, but not the whole prefix.
const (
	minOwnNetBits4 = 8
	minOwnNetBits6 = 32
)

// OwnNet answers whether an address is this machine's own or on one of its
// directly attached networks. A machine with a public IPv4 LAN or a global
// IPv6 /64 has neighbors (the router at prefix::1, a NAS, its own services
// listening on ::) that BlockedAddr alone reads as public.
type OwnNet struct {
	list    InterfacePrefixes
	mu      sync.Mutex
	at      time.Time
	cached  []netip.Prefix
	fetched bool
	now     func() time.Time
}

// NewOwnNet returns an OwnNet over list. A nil list reads this machine's own
// interfaces and connected routes (DefaultInterfacePrefixes).
func NewOwnNet(list InterfacePrefixes) *OwnNet {
	if list == nil {
		list = DefaultInterfacePrefixes
	}
	return &OwnNet{list: list, now: time.Now}
}

// prefixes returns the cached list, refreshing it after ownNetTTL. When a
// refresh fails the previous list is kept; with no list at all, ok is false
// and the caller refuses (it cannot tell what is local).
func (o *OwnNet) prefixes() ([]netip.Prefix, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.fetched || o.now().Sub(o.at) >= ownNetTTL {
		if l, err := o.list(); err == nil {
			o.cached, o.at, o.fetched = l, o.now(), true
		} else if !o.fetched {
			return nil, false
		}
	}
	return o.cached, true
}

// Contains reports whether a equals an interface address or falls inside an
// interface's on-link prefix. It fails closed when the list is unavailable.
func (o *OwnNet) Contains(a netip.Addr) bool {
	if o == nil || o.list == nil || o.now == nil || !a.IsValid() {
		return true
	}
	a = a.Unmap().WithZone("")
	list, ok := o.prefixes()
	if !ok {
		return true
	}
	if ownNetContains(list, a) {
		return true
	}
	if nat64.Contains(a) {
		b := a.As16()
		v4 := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
		return ownNetContains(list, v4)
	}
	return false
}

func ownNetContains(list []netip.Prefix, a netip.Addr) bool {
	for _, p := range list {
		if !p.IsValid() {
			continue
		}
		ip := p.Addr().Unmap().WithZone("")
		bits := p.Bits()
		if p.Addr().Is4In6() {
			bits -= 96
			if bits < 0 {
				bits = 0
			}
		}
		if ip == a {
			return true
		}
		if ip.Is4() != a.Is4() {
			continue
		}
		min := minOwnNetBits6
		if ip.Is4() {
			min = minOwnNetBits4
		}
		if bits < min {
			continue
		}
		if netip.PrefixFrom(ip, bits).Masked().Contains(a) {
			return true
		}
	}
	return false
}
