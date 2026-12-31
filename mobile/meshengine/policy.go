package meshengine

import (
	"encoding/binary"
	"net/netip"
	"sync"
	"time"
)

const maxFlows = 256

type flow struct{ local, remote netip.AddrPort }
type policy struct {
	peers  map[netip.Addr]uint16 // immutable snapshot
	mu     sync.Mutex
	flows  map[flow]time.Time
	closed bool
}

func newPolicy(peers map[netip.Addr]uint16) *policy {
	return &policy{peers: peers, flows: make(map[flow]time.Time)}
}

// TCP only, no fragments or extension headers. Reject ambiguous encodings
// before they can reach either WireGuard or the platform IP stack.
func tcpPacket(b []byte) (src, dst netip.AddrPort, flags byte, ok bool) {
	if len(b) == 0 || len(b) > MTU {
		return
	}
	var s, d netip.Addr
	var off int
	switch b[0] >> 4 {
	case 4:
		if len(b) < 40 || b[9] != 6 || int(binary.BigEndian.Uint16(b[2:4])) != len(b) || binary.BigEndian.Uint16(b[6:8])&0xbfff != 0 {
			return
		}
		off = int(b[0]&15) * 4
		if off != 20 || off+20 > len(b) {
			return
		}
		s = netip.AddrFrom4([4]byte(b[12:16]))
		d = netip.AddrFrom4([4]byte(b[16:20]))
	case 6:
		if len(b) < 60 || b[6] != 6 || int(binary.BigEndian.Uint16(b[4:6]))+40 != len(b) {
			return
		}
		off = 40
		s = netip.AddrFrom16([16]byte(b[8:24]))
		d = netip.AddrFrom16([16]byte(b[24:40]))
	default:
		return
	}
	h := int(b[off+12]>>4) * 4
	if h < 20 || off+h > len(b) {
		return
	}
	src = netip.AddrPortFrom(s, binary.BigEndian.Uint16(b[off:off+2]))
	dst = netip.AddrPortFrom(d, binary.BigEndian.Uint16(b[off+2:off+4]))
	flags = b[off+13]
	ok = src.Port() != 0 && dst.Port() != 0
	return
}

func (p *policy) allow(b []byte, outbound bool) bool {
	src, dst, flags, ok := tcpPacket(b)
	if !ok {
		return false
	}
	local, remote := src, dst
	if !outbound {
		local, remote = dst, src
	}
	if port, ok := p.peers[remote.Addr()]; !ok || port != remote.Port() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	f := flow{local, remote}
	now := time.Now()
	if !outbound {
		expiry, found := p.flows[f]
		// No remotely initiated TCP connection, even to an approved source port.
		if !found || now.After(expiry) || flags&2 != 0 && flags&16 == 0 {
			return false
		}
	} else if _, found := p.flows[f]; !found && len(p.flows) >= maxFlows {
		for k, expiry := range p.flows {
			if now.After(expiry) {
				delete(p.flows, k)
			}
		}
		if len(p.flows) >= maxFlows {
			return false
		}
	}
	p.flows[f] = now.Add(5 * time.Minute)
	return true
}

func (p *policy) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	clear(p.flows)
}
