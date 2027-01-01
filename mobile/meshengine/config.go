// Package meshengine embeds the pinned Tailscale core for mobile packet tunnels.
// It is independent of the node runtime. See README.md for binding requirements.
package meshengine

import (
	"errors"
	"net/netip"
	"net/url"
	"sync"
)

const (
	MTU         = 1280
	QueueDepth  = 64
	MaxPeers    = 16
	MemoryLimit = 24 << 20
	BufferLimit = 2 << 20
)

var (
	ErrClosed     = errors.New("mesh engine closed")
	ErrWouldBlock = errors.New("packet queue full; retry after draining")
	ErrDenied     = errors.New("packet outside approved TCP flow")
	ErrPacket     = errors.New("invalid or oversized IP packet")
)

// Config contains no credentials. Approval is supplied by the enrollment layer,
// never inferred from peers advertised by the coordination server.
type Config struct {
	mu         sync.Mutex
	controlURL string
	peers      map[netip.Addr]uint16
}

func NewConfig(controlURL string) (*Config, error) {
	u, err := url.Parse(controlURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("control URL must be an HTTPS origin")
	}
	if u.Path != "" && u.Path != "/" {
		return nil, errors.New("control URL must be an HTTPS origin")
	}
	return &Config{controlURL: controlURL, peers: make(map[netip.Addr]uint16)}, nil
}

// ApprovePeer permits one exact mesh address and TCP port. Call once per address
// for dual-stack peers. Prefixes, exit nodes and subnet routes are not accepted.
func (c *Config) ApprovePeer(address string, port int) error {
	a, err := netip.ParseAddr(address)
	if err != nil || a.Zone() != "" || a.Is4In6() || !meshAddress(a) || port < 1 || port > 65535 {
		return errors.New("approval requires a mesh host address and TCP port")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.peers[a]; !ok && len(c.peers) >= MaxPeers {
		return errors.New("approved peer limit exceeded")
	}
	c.peers[a] = uint16(port)
	return nil
}

func meshAddress(a netip.Addr) bool {
	return netip.MustParsePrefix("100.64.0.0/10").Contains(a) || netip.MustParsePrefix("fd7a:115c:a1e0::/48").Contains(a)
}

// Callbacks are serialized by the core for each callback type. They must return
// promptly and must not call Start, Stop or Revoke. Dispatch UI work separately.
// SetRoutes must apply local addresses and host routes before returning. Empty
// strings clear tunnel settings. Neither DNS nor default routes are supplied.
type Callbacks interface {
	OnState(state string)
	SetRoutes(localAddresses, hostRoutes string) error
}
