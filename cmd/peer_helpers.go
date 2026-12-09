// cmd/peer_helpers.go
package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
)

// A command that starts its own mesh connection sees an empty peer list until
// the first netmap arrives, a moment after the connection reports Running.
// Name lookups wait for that list (bounded) instead of failing at once.
var (
	peersFn       = network.GetGlobalPeers
	peerListWait  = 10 * time.Second
	peerListPoll  = 250 * time.Millisecond
	peerRetryWait = time.Second
)

// errMeshNotReady means no peer list arrived within peerListWait.
var errMeshNotReady = errors.New("mesh not ready yet: no peer list has arrived; try again in a few seconds, or use the peer's mesh IP")

var errPeerNotFound = errors.New("not found on network")

// waitForPeers returns the first non-empty peer list, polling until ctx ends.
// A failed read is returned at once: only an empty list means "not yet".
func waitForPeers(ctx context.Context) ([]network.PeerInfo, error) {
	for {
		peers, err := peersFn(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get peers: %w", err)
		}
		if len(peers) > 0 {
			return peers, nil
		}
		select {
		case <-ctx.Done():
			return nil, errMeshNotReady
		case <-time.After(peerListPoll):
		}
	}
}

// meshName is the peer's name on the mesh (the first label of its MagicDNS
// name), which can differ from the hostname it reports.
func meshName(p network.PeerInfo) string {
	name, _, _ := strings.Cut(strings.TrimSuffix(p.DNSName, "."), ".")
	return name
}

// displayName is how a resolved peer is shown: its hostname, else its mesh name.
func displayName(p network.PeerInfo) string {
	if p.Hostname != "" {
		return p.Hostname
	}
	return meshName(p)
}

// matchPeer finds the one peer a name means. A peer answers to its mesh name,
// its full MagicDNS name and the hostname it reports (an alias). Exact names
// are tried first, then case-insensitive ones and, when allowPrefix is set, a
// prefix of either name. A step that fits several peers (one's mesh name is
// another's hostname, say) picks the one online among them, or fails as
// ambiguous rather than picking at random.
func matchPeer(peers []network.PeerInfo, name string, allowPrefix bool) (network.PeerInfo, error) {
	full := strings.TrimSuffix(name, ".")
	lower := strings.ToLower(full)
	same := func(a, b string) bool { return a != "" && a == b }
	fold := func(a, b string) bool { return a != "" && strings.EqualFold(a, b) }
	steps := []func(network.PeerInfo) bool{
		func(p network.PeerInfo) bool {
			return same(meshName(p), full) || same(strings.TrimSuffix(p.DNSName, "."), full) || same(p.Hostname, full)
		},
		func(p network.PeerInfo) bool {
			return fold(meshName(p), full) || fold(strings.TrimSuffix(p.DNSName, "."), full) || fold(p.Hostname, full)
		},
	}
	if allowPrefix {
		steps = append(steps, func(p network.PeerInfo) bool {
			return strings.HasPrefix(strings.ToLower(meshName(p)), lower) || strings.HasPrefix(strings.ToLower(p.Hostname), lower)
		})
	}
	for _, fits := range steps {
		var hits, online []network.PeerInfo
		for _, p := range peers {
			if p.IP != "" && fits(p) {
				hits = append(hits, p)
				if p.Online {
					online = append(online, p)
				}
			}
		}
		switch {
		case len(hits) == 1:
			return hits[0], nil
		case len(online) == 1:
			return online[0], nil
		case len(hits) > 1:
			var names []string
			for _, p := range hits {
				names = append(names, fmt.Sprintf("%s (%s)", meshName(p), p.IP))
			}
			sort.Strings(names)
			return network.PeerInfo{}, fmt.Errorf("peer '%s' is ambiguous: it matches %s; use the mesh name or IP", name, strings.Join(names, ", "))
		}
	}
	// A longer name than a peer's (an OS hostname with a suffix, say) is most
	// likely that peer, but it is only suggested, never chosen.
	seen := map[string]bool{}
	var near []string
	for _, p := range peers {
		for _, n := range []string{meshName(p), p.Hostname} {
			if len(n) >= 3 && !seen[n] && strings.HasPrefix(lower, strings.ToLower(n)) {
				seen[n] = true
				near = append(near, "'"+n+"'")
			}
		}
	}
	if len(near) > 0 {
		sort.Strings(near)
		return network.PeerInfo{}, fmt.Errorf("peer '%s' %w (did you mean %s?)", name, errPeerNotFound, strings.Join(near, " or "))
	}
	return network.PeerInfo{}, fmt.Errorf("peer '%s' %w", name, errPeerNotFound)
}

// resolvePeer resolves a peer identifier (mesh name, hostname or IP) to its
// network IP. Returns the resolved IP, the peer's name (if resolved from a
// name), and any error.
func resolvePeer(peer string) (ip string, hostname string, err error) {
	// Check if it's already an IP address
	if isValidIP(peer) {
		return peer, "", nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), peerListWait)
	defer cancel()
	peers, err := waitForPeers(ctx)
	if err != nil {
		return "", "", err
	}
	p, err := matchPeer(peers, peer, true)
	if errors.Is(err, errPeerNotFound) {
		// The first list can still be filling in; look once more.
		time.Sleep(peerRetryWait)
		again, cancelAgain := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancelAgain()
		if more, lerr := peersFn(again); lerr == nil && len(more) > 0 {
			p, err = matchPeer(more, peer, true)
		}
	}
	if err != nil {
		return "", "", err
	}
	return p.IP, displayName(p), nil
}

// meshNameDialer resolves a bare peer name (no dots) to its mesh IP before
// dialing, with the same hostname alias as resolvePeer. Only the first lookup
// waits for the first peer list; once a list has been seen or that wait has
// run out, later lookups read the list once, so a mesh with no other peers
// does not stall every connection. Prefixes are not guessed, and anything it
// cannot resolve is dialed as given, so MagicDNS and other names behave as
// before.
func meshNameDialer(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	var waited atomic.Bool
	return func(ctx context.Context, netw, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err == nil && host != "" && !isValidIP(host) && !strings.Contains(host, ".") {
			var peers []network.PeerInfo
			var perr error
			if waited.Load() {
				peers, perr = peersFn(ctx)
			} else {
				wctx, cancel := context.WithTimeout(ctx, peerListWait)
				peers, perr = waitForPeers(wctx)
				cancel()
				if perr == nil || errors.Is(perr, errMeshNotReady) {
					waited.Store(true)
				}
			}
			if perr == nil {
				if p, merr := matchPeer(peers, host, false); merr == nil {
					addr = net.JoinHostPort(p.IP, port)
				}
			}
		}
		return dial(ctx, netw, addr)
	}
}

// isValidIP checks if the string is a valid IP address.
func isValidIP(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

// ensureNetworkConnectedFn indirects ensureNetworkConnected so tests (e.g.
// connectToNode's routing tests, #754) can stub it without a live mesh.
// Mirrors the listenVPNFn pattern in cmd/controlcenter.go.
var ensureNetworkConnectedFn = ensureNetworkConnected

// ensureNetworkConnected verifies the network connection and reconnects if needed.
// Returns an error if the network cannot be established.
func ensureNetworkConnected(ctx context.Context) error {
	if !network.HasState() {
		return fmt.Errorf("not connected to AceTeam Network - run 'citadel login' first")
	}

	connected, err := network.VerifyOrReconnect(ctx)
	if !connected {
		if err != nil {
			return fmt.Errorf("failed to connect to network: %w", err)
		}
		return fmt.Errorf("not connected to AceTeam Network")
	}

	return nil
}

// suggestAvailablePeers prints a list of available peers that can be connected to.
func suggestAvailablePeers() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	peers, err := peersFn(ctx)
	if err != nil {
		return
	}
	myIP, _ := network.GetGlobalIPv4()
	writePeerSuggestions(os.Stdout, peers, myIP)
}

// writePeerSuggestions lists the online peers other than myIP, with each
// one's mesh name where it differs from its hostname. An empty list means the
// mesh has not sent one yet, which is not the same as no peers being online.
func writePeerSuggestions(w io.Writer, peers []network.PeerInfo, myIP string) {
	if len(peers) == 0 {
		fmt.Fprintln(w, "\nNo peer list yet: the mesh is not ready. Try again in a few seconds, or use the peer's mesh IP.")
		return
	}

	// Filter to online peers
	var onlinePeers []network.PeerInfo
	for _, p := range peers {
		if p.Online && p.IP != "" && p.IP != myIP {
			onlinePeers = append(onlinePeers, p)
		}
	}

	if len(onlinePeers) == 0 {
		fmt.Fprintln(w, "\nNo other peers are currently online.")
		return
	}

	fmt.Fprintln(w, "\nAvailable peers:")
	for _, p := range onlinePeers {
		if m := meshName(p); m != "" && m != p.Hostname {
			fmt.Fprintf(w, "  - %s (%s), mesh name %s\n", displayName(p), p.IP, m)
			continue
		}
		fmt.Fprintf(w, "  - %s (%s)\n", displayName(p), p.IP)
	}
}

// parsePeerPort parses a "peer:port" string and returns the peer and port.
func parsePeerPort(s string) (peer string, port string, err error) {
	// Handle IPv6 addresses in brackets: [::1]:8080
	if strings.HasPrefix(s, "[") {
		end := strings.Index(s, "]")
		if end == -1 {
			return "", "", fmt.Errorf("invalid address format: unclosed bracket")
		}
		peer = s[1:end]
		rest := s[end+1:]
		if !strings.HasPrefix(rest, ":") {
			return "", "", fmt.Errorf("invalid address format: missing port")
		}
		port = rest[1:]
		return peer, port, nil
	}

	// Simple hostname:port or ip:port
	lastColon := strings.LastIndex(s, ":")
	if lastColon == -1 {
		return "", "", fmt.Errorf("invalid address format: missing port (use peer:port)")
	}

	peer = s[:lastColon]
	port = s[lastColon+1:]

	if peer == "" {
		return "", "", fmt.Errorf("invalid address format: missing peer")
	}
	if port == "" {
		return "", "", fmt.Errorf("invalid address format: missing port")
	}

	return peer, port, nil
}
