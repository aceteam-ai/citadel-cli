// cmd/socks_exit.go
package cmd

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/socks"
	"github.com/aceteam-ai/citadel-cli/services"
	"golang.org/x/net/proxy"
)

// parseExitTarget splits a `citadel socks --exit` value into the relay node
// and the relay port. A bare node uses services.EgressRelayPort, the port the
// on-node egress relay listens on; "node:port" or "[v6]:port" names another.
func parseExitTarget(s string) (peer string, port int, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", 0, fmt.Errorf("empty --exit value")
	}
	host, portStr, splitErr := net.SplitHostPort(s)
	if splitErr != nil {
		// No port given: the whole value is the node. A bare IPv6 literal
		// also lands here and is accepted as is.
		if strings.ContainsAny(s, "[]") {
			return "", 0, fmt.Errorf("invalid --exit value %q", s)
		}
		if strings.Count(s, ":") == 1 {
			return "", 0, fmt.Errorf("invalid --exit value %q: expected node or node:port", s)
		}
		return s, services.EgressRelayPort, nil
	}
	if host == "" {
		return "", 0, fmt.Errorf("invalid --exit value %q: missing node", s)
	}
	p, perr := strconv.Atoi(portStr)
	if perr != nil || p < 1 || p > 65535 {
		return "", 0, fmt.Errorf("invalid --exit port %q", portStr)
	}
	return host, p, nil
}

// contextDialer adapts a socks.Dialer to proxy.Dialer and proxy.ContextDialer,
// so the SOCKS5 client below reaches the relay through it (the mesh dial).
type contextDialer socks.Dialer

func (d contextDialer) Dial(network, addr string) (net.Conn, error) {
	return d(context.Background(), network, addr)
}

func (d contextDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d(ctx, network, addr)
}

// exitRelayDialer returns a socks.Dialer that opens every connection through
// the egress relay at relayAddr: it dials relayAddr with dial (the mesh), then
// asks the relay for a SOCKS5 CONNECT to the client's target. A hostname target
// is passed to the relay unresolved, so DNS resolution and the egress itself
// both happen on the exit node. No SOCKS credentials are sent: the relay
// authorizes by the caller's verified mesh identity.
func exitRelayDialer(relayAddr string, dial socks.Dialer) (socks.Dialer, error) {
	d, err := proxy.SOCKS5("tcp", relayAddr, nil, contextDialer(dial))
	if err != nil {
		return nil, err
	}
	cd, ok := d.(proxy.ContextDialer)
	if !ok {
		return nil, fmt.Errorf("socks5 client does not support contexts")
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := cd.DialContext(ctx, network, addr)
		if err != nil {
			return nil, fmt.Errorf("via exit relay %s: %w", relayAddr, err)
		}
		return conn, nil
	}, nil
}
