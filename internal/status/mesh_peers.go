package status

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
	"unicode/utf8"
)

const (
	// MeshPeersMaxPeers bounds the peer list one reply carries.
	MeshPeersMaxPeers = 512
	// meshPeersFieldBytes bounds each string field in a reply.
	meshPeersFieldBytes = 256
	// meshPeersTimeout bounds one read of the worker's own mesh state.
	meshPeersTimeout = 3 * time.Second
)

// MeshPeer is the whole of what the loopback peers route says about one mesh
// peer: name, address, reachability and the WireGuard session protocol. It
// deliberately carries nothing else the mesh library knows.
type MeshPeer struct {
	Hostname string `json:"hostname"`
	IP       string `json:"ip,omitempty"`
	Online   bool   `json:"online"`
	// Protocol is the WireGuard session protocol of the worker's own current
	// session with the peer ("wg-v1" or "wg-v1-ts-pqh-v1"); empty when no
	// session exists yet.
	Protocol string `json:"protocol,omitempty"`
}

// MeshPeersEnvelope is the GET /mesh/peers response body.
type MeshPeersEnvelope struct {
	// Source names whose sessions the protocols describe. It is always
	// "worker": the process serving this route.
	Source    string     `json:"source"`
	Peers     []MeshPeer `json:"peers"`
	Truncated bool       `json:"truncated,omitempty"`
}

// MeshPeersSourceWorker is the Source value this route reports.
const MeshPeersSourceWorker = "worker"

// MeshPeersProvider reads the running worker's own view of its mesh peers.
type MeshPeersProvider func(ctx context.Context) ([]MeshPeer, error)

// requireLoopbackDirect admits only a connection whose source address is
// loopback and that carries no forwarding header (X-Forwarded-For, Forwarded,
// X-Real-IP). Unlike requireStatusRead it refuses a mesh peer, a LAN caller
// and a token, and it refuses a request an HTTP proxy relayed with a
// forwarding header. It does not identify the caller: any local process can
// connect, and a plain TCP forwarder that dials loopback and adds no header is
// indistinguishable from a local client. The route is therefore safe only
// because its reply is limited to hostname, mesh address, online state and
// protocol; it is not an access boundary against anything running on this
// machine.
func requireLoopbackDirect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ip, ok := addrIP(r.RemoteAddr)
		if !ok || !ip.IsLoopback() || hasForwardingHeader(r) {
			writeJSONError(w, "this endpoint is available only to direct loopback callers", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// handleMeshPeers serves GET /mesh/peers: the worker's own mesh peers with the
// WireGuard protocol of the worker's sessions. A separate CLI process runs its
// own mesh instance and negotiates its own sessions, so only the long-running
// worker can say which handshake its peers actually use.
func (s *Server) handleMeshPeers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), meshPeersTimeout)
	defer cancel()
	peers, err := s.meshPeers(ctx)
	if err != nil {
		writeJSONError(w, "mesh peers unavailable", http.StatusServiceUnavailable)
		return
	}
	env := MeshPeersEnvelope{Source: MeshPeersSourceWorker, Peers: BoundMeshPeers(peers)}
	if len(peers) > MeshPeersMaxPeers {
		env.Truncated = true
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(env)
}

// BoundMeshPeers returns a copy limited to MeshPeersMaxPeers entries with every
// string field cut to a valid, bounded length. It never returns nil.
func BoundMeshPeers(in []MeshPeer) []MeshPeer {
	if len(in) > MeshPeersMaxPeers {
		in = in[:MeshPeersMaxPeers]
	}
	out := make([]MeshPeer, 0, len(in))
	for _, p := range in {
		out = append(out, MeshPeer{
			Hostname: boundMeshPeerField(p.Hostname),
			IP:       boundMeshPeerField(p.IP),
			Online:   p.Online,
			Protocol: boundMeshPeerField(p.Protocol),
		})
	}
	return out
}

func boundMeshPeerField(s string) string {
	if len(s) > meshPeersFieldBytes {
		s = s[:meshPeersFieldBytes]
	}
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return s
}
