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

// matchPeer finds the one peer a name means. Only names the control plane
// assigns resolve: the mesh name and the full MagicDNS name (case-insensitive),
// then, when allowPrefix is set, a prefix of the mesh name. The hostname a
// peer reports is its own claim, and any org member can report any hostname,
// so it never resolves to a peer; a name that only matches one gets a
// suggestion of that peer's mesh name instead. Several matches are ambiguous,
// whichever of them are online.
func matchPeer(peers []network.PeerInfo, name string, allowPrefix bool) (network.PeerInfo, error) {
	full := strings.TrimSuffix(name, ".")
	lower := strings.ToLower(full)
	steps := []func(network.PeerInfo) bool{
		func(p network.PeerInfo) bool {
			m := meshName(p)
			return m != "" && (strings.EqualFold(m, full) || strings.EqualFold(strings.TrimSuffix(p.DNSName, "."), full))
		},
	}
	if allowPrefix {
		steps = append(steps, func(p network.PeerInfo) bool {
			m := meshName(p)
			return m != "" && strings.HasPrefix(strings.ToLower(m), lower)
		})
	}
	for _, fits := range steps {
		var hits []network.PeerInfo
		for _, p := range peers {
			if p.IP != "" && fits(p) {
				hits = append(hits, p)
			}
		}
		switch {
		case len(hits) == 1:
			return hits[0], nil
		case len(hits) > 1:
			var names []string
			for _, p := range hits {
				names = append(names, fmt.Sprintf("%s (%s)", meshName(p), p.IP))
			}
			sort.Strings(names)
			return network.PeerInfo{}, fmt.Errorf("peer '%s' is ambiguous: it matches %s; use the full mesh name or IP", name, strings.Join(names, ", "))
		}
	}
	// Suggest, never choose: mesh names of peers reporting this hostname, and
	// mesh names the given name starts with (a suffixed hostname, say).
	seen := map[string]bool{}
	var near []string
	for _, p := range peers {
		m := meshName(p)
		if m == "" || p.IP == "" || seen[m] {
			continue
		}
		if strings.EqualFold(p.Hostname, full) || (len(m) >= 3 && strings.HasPrefix(lower, strings.ToLower(m))) {
			seen[m] = true
			near = append(near, "'"+m+"'")
		}
	}
	if len(near) > 0 {
		sort.Strings(near)
		return network.PeerInfo{}, fmt.Errorf("peer '%s' %w; peers are named by their mesh name (did you mean %s?)", name, errPeerNotFound, strings.Join(near, " or "))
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
	return p.IP, meshName(p), nil
}

// firstPeerListDialer holds the first dial of a bare name (no dots) until the
// first peer list has arrived, bounded by peerListWait, so a mesh name dialed
// right after start resolves through MagicDNS instead of failing. It never
// rewrites an address: every name is dialed as given. localhost is never held,
// and only the first such dial in the process waits.
func firstPeerListDialer(dial func(ctx context.Context, network, addr string) (net.Conn, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {
	var waited atomic.Bool
	return func(ctx context.Context, netw, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err == nil && host != "" && !waited.Load() && !isValidIP(host) && !strings.Contains(host, ".") && !strings.EqualFold(host, "localhost") {
			wctx, cancel := context.WithTimeout(ctx, peerListWait)
			_, perr := waitForPeers(wctx)
			cancel()
			if perr == nil || errors.Is(perr, errMeshNotReady) {
				waited.Store(true)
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

// writePeerSuggestions lists the online peers other than myIP by mesh name,
// with the hostname each reports where it differs. An empty list means the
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
		m := meshName(p)
		switch {
		case m == "":
			fmt.Fprintf(w, "  - %s (no mesh name; use the IP)\n", p.IP)
		case p.Hostname != "" && p.Hostname != m:
			fmt.Fprintf(w, "  - %s (%s), reports hostname %s\n", m, p.IP, p.Hostname)
		default:
			fmt.Fprintf(w, "  - %s (%s)\n", m, p.IP)
		}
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
