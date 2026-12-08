package mesh

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Target resolution errors. They are values so a caller (the local client
// socket) can map them to a stable response without parsing text.
var (
	ErrTargetEmpty     = errors.New("no target node given")
	ErrTargetIsAddress = errors.New("target must be a node name or stable id, not an address")
	ErrTargetNotFound  = errors.New("no online peer matches that node")
	ErrTargetAmbiguous = errors.New("more than one online peer matches that node; use its stable id")
)

// maxIdentifyPeers bounds the stable-id fallback so a large fabric cannot make
// one lookup open a WhoIs query per peer without limit.
const maxIdentifyPeers = 64

// identifyTimeout bounds one stable-id lookup.
const identifyTimeout = 3 * time.Second

// TargetIdentifier returns the coordination server's verified view of the peer
// at ip: its stable device id and node name. Production wraps network.WhoIsPeer.
type TargetIdentifier func(ctx context.Context, ip string) (stableID, nodeName string, err error)

// ResolveOptions tunes ResolveTarget.
type ResolveOptions struct {
	// SelfIP excludes this node.
	SelfIP string
	// Identify enables matching by stable id (and by node name when it differs
	// from the hostname). Without it only hostnames match.
	Identify TargetIdentifier
}

// ResolveTarget picks the one online mesh peer a caller named. The caller names a
// node, never an address: an IP literal is refused so a local caller cannot steer
// the node at an arbitrary host. Matching is by hostname first (cheap, from the
// peer list), then by stable id or node name through Identify (WhoIs).
func ResolveTarget(ctx context.Context, lister PeerLister, target string, opts ResolveOptions) (Peer, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return Peer{}, ErrTargetEmpty
	}
	if _, err := netip.ParseAddr(target); err == nil {
		return Peer{}, ErrTargetIsAddress
	}
	peers, err := lister(ctx)
	if err != nil {
		return Peer{}, fmt.Errorf("list mesh peers: %w", err)
	}
	var online []Peer
	for _, p := range peers {
		if p.IP == "" || !p.Online || (opts.SelfIP != "" && p.IP == opts.SelfIP) {
			continue
		}
		online = append(online, p)
	}

	var byName []Peer
	for _, p := range online {
		if strings.EqualFold(p.Hostname, target) {
			byName = append(byName, p)
		}
	}
	switch len(byName) {
	case 1:
		return byName[0], nil
	case 0:
	default:
		return Peer{}, ErrTargetAmbiguous
	}

	if opts.Identify == nil {
		return Peer{}, ErrTargetNotFound
	}
	if len(online) > maxIdentifyPeers {
		online = online[:maxIdentifyPeers]
	}
	var (
		mu      sync.Mutex
		matches []Peer
		wg      sync.WaitGroup
	)
	for _, p := range online {
		wg.Add(1)
		go func(p Peer) {
			defer wg.Done()
			ictx, cancel := context.WithTimeout(ctx, identifyTimeout)
			defer cancel()
			stable, name, err := opts.Identify(ictx, p.IP)
			if err != nil {
				return
			}
			if (stable != "" && stable == target) || (name != "" && strings.EqualFold(name, target)) {
				mu.Lock()
				matches = append(matches, p)
				mu.Unlock()
			}
		}(p)
	}
	wg.Wait()
	switch len(matches) {
	case 0:
		return Peer{}, ErrTargetNotFound
	case 1:
		return matches[0], nil
	default:
		return Peer{}, ErrTargetAmbiguous
	}
}
