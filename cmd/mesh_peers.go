package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/tui/dashboard"
)

// Peer-list sources reported by `citadel status`.
const (
	peersSourceWorker = dashboard.PeersSourceWorker // protocols come from the running worker's own sessions
	peersSourceLocal  = dashboard.PeersSourceLocal  // protocols come from this CLI process's own sessions
)

// workerMeshPeers is the running worker's provider for GET /mesh/peers. It
// reads this process's own mesh view and keeps only name, address, online
// state and the session protocol; the node's own entry is dropped.
func workerMeshPeers(ctx context.Context) ([]status.MeshPeer, error) {
	peers, err := network.GetGlobalPeers(ctx)
	if err != nil {
		return nil, err
	}
	myIP, _ := network.GetGlobalIPv4()
	return meshPeersFromNetwork(peers, myIP), nil
}

// meshPeersFromNetwork projects network peers onto the route's field set.
func meshPeersFromNetwork(peers []network.PeerInfo, selfIP string) []status.MeshPeer {
	out := make([]status.MeshPeer, 0, len(peers))
	for _, p := range peers {
		if selfIP != "" && p.IP == selfIP {
			continue
		}
		out = append(out, status.MeshPeer{
			Hostname: p.Hostname,
			IP:       p.IP,
			Online:   p.Online,
			Protocol: p.Protocol,
		})
	}
	return out
}

// meshPeersProbeTimeout bounds the loopback read of the worker's peer list.
var meshPeersProbeTimeout = 3 * time.Second

// probeWorkerMeshPeers reads the running worker's peer list over the existing
// loopback status port. ok is false when no worker answered with a usable
// list (no status server, a worker predating the route, a refusal or a
// malformed reply); callers then fall back to their own view.
func probeWorkerMeshPeers() (peers []status.MeshPeer, ok bool) {
	port := resolveStatusPort()
	if port <= 0 {
		return nil, false
	}
	body, err := httpGetBodyErr(&http.Client{Timeout: meshPeersProbeTimeout},
		fmt.Sprintf("http://127.0.0.1:%d/mesh/peers", port))
	if err != nil {
		return nil, false
	}
	var env status.MeshPeersEnvelope
	if json.Unmarshal(body, &env) != nil || env.Source != status.MeshPeersSourceWorker {
		return nil, false
	}
	return status.BoundMeshPeers(env.Peers), true
}

// probeWorkerMeshPeersFn is the seam tests replace.
var probeWorkerMeshPeersFn = probeWorkerMeshPeers

// applyPeerProtocols sets each peer's Protocol and reports where it came from.
// When the running worker answered, its sessions are the truth: a protocol this
// process saw for a peer the worker has no session with is cleared, because a
// separate CLI process negotiates its own sessions and would otherwise be
// mistaken for the worker's. Without a worker the CLI's own values stay, and
// the source says so.
func applyPeerProtocols(peers []network.PeerInfo) (out []network.PeerInfo, source string) {
	out = append([]network.PeerInfo(nil), peers...)
	workerPeers, ok := probeWorkerMeshPeersFn()
	if !ok {
		return out, peersSourceLocal
	}
	byIP := make(map[string]string, len(workerPeers))
	for _, wp := range workerPeers {
		if wp.IP != "" {
			byIP[wp.IP] = wp.Protocol
		}
	}
	for i := range out {
		out[i].Protocol = byIP[out[i].IP]
	}
	return out, peersSourceWorker
}

// peersSourceNote explains, for the text output, whose sessions the protocol
// labels describe.
func peersSourceNote(source string) string {
	if source == peersSourceWorker {
		return "protocol from the running worker's own sessions"
	}
	return "no running worker answered; protocol (if shown) is from this command's own sessions, not the worker's"
}
