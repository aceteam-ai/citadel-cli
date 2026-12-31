package network

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"time"

	"tailscale.com/ipn/ipnstate"
)

// MeshStatusSchemaVersion is the version of the MeshStatusReport JSON shape
// printed by `citadel mesh status --json` (citadel-cli#2212). A desktop app
// reads this shape, so a field is only added, never renamed or retyped,
// without bumping it.
const MeshStatusSchemaVersion = 1

// Peer connection paths reported in MeshPeerStatus.Path.
const (
	MeshPathDirect    = "direct"     // a direct UDP path; Endpoint names it
	MeshPathRelay     = "relay"      // through a relay server; RelayRegion names it
	MeshPathPeerRelay = "peer_relay" // through another node acting as a relay
	MeshPathNone      = "none"       // no path in use (idle or unreachable)
)

// Tunnel detail tokens. The detail is a closed set so no error text, URL or
// host name reaches the report.
const (
	MeshTunnelDetailNotLoggedIn  = "not_logged_in"
	MeshTunnelDetailNotConnected = "not_connected"
	MeshTunnelDetailUnavailable  = "status_unavailable"
)

// MeshStatusReport is the fixed-schema mesh view for the desktop app.
type MeshStatusReport struct {
	SchemaVersion int              `json:"schema_version"`
	GeneratedAt   string           `json:"generated_at"`
	Tunnel        MeshTunnel       `json:"tunnel"`
	Peers         []MeshPeerStatus `json:"peers"`
}

// MeshTunnel describes this node's own mesh connection.
type MeshTunnel struct {
	// Up is true when this process's mesh backend is running.
	Up bool `json:"up"`
	// BackendState is the mesh library's state name (e.g. "Running").
	BackendState string `json:"backend_state,omitempty"`
	// Detail is a closed-set reason when Up is false.
	Detail string `json:"detail,omitempty"`
	// ControlPlane is the running worker's control-session state
	// (connected, stale or unknown), read from its marker. This process's
	// own backend is not the authority for it (citadel-cli#1497).
	ControlPlane string `json:"control_plane"`
	// LastMapUpdateAt is the worker's last healthy map update, RFC 3339 UTC.
	LastMapUpdateAt string `json:"last_map_update_at,omitempty"`
	// LastMapUpdateAgeSeconds is the age of LastMapUpdateAt at GeneratedAt.
	LastMapUpdateAgeSeconds *int64 `json:"last_map_update_age_seconds,omitempty"`
	// IPs are this node's mesh addresses.
	IPs []string `json:"ips"`
}

// MeshPeerStatus is one peer as seen by this process. Traffic counters are
// cumulative for this process's sessions; a caller derives a rate from two
// reports.
type MeshPeerStatus struct {
	Name            string   `json:"name"`
	DNSName         string   `json:"dns_name,omitempty"`
	Owner           string   `json:"owner,omitempty"`
	IPs             []string `json:"ips"`
	Online          bool     `json:"online"`
	Path            string   `json:"path"`
	Endpoint        string   `json:"endpoint,omitempty"`
	RelayRegion     string   `json:"relay_region,omitempty"`
	LastHandshakeAt string   `json:"last_handshake_at,omitempty"`
	RxBytes         int64    `json:"rx_bytes"`
	TxBytes         int64    `json:"tx_bytes"`
}

// NewMeshStatusReport returns an empty report with the control-plane fields
// filled from the worker's marker. Callers that cannot read a backend status
// use it as is, with Tunnel.Detail set.
func NewMeshStatusReport(marker *MeshSessionMarker, now time.Time) MeshStatusReport {
	now = now.UTC()
	r := MeshStatusReport{
		SchemaVersion: MeshStatusSchemaVersion,
		GeneratedAt:   now.Format(time.RFC3339),
		Tunnel: MeshTunnel{
			ControlPlane: string(MeshControlStateFor(marker, now)),
			IPs:          []string{},
		},
		Peers: []MeshPeerStatus{},
	}
	if marker != nil && !marker.LastMapUpdateAt.IsZero() {
		r.Tunnel.LastMapUpdateAt = marker.LastMapUpdateAt.UTC().Format(time.RFC3339)
		age := int64(now.Sub(marker.LastMapUpdateAt) / time.Second)
		if age < 0 {
			age = 0
		}
		r.Tunnel.LastMapUpdateAgeSeconds = &age
	}
	return r
}

// BuildMeshStatus projects a mesh library status onto the report. It keeps
// the same owner filter as GetPeers: only peers of this node's owner are
// listed, or all peers when the owner is unknown. Peers are sorted by name,
// then first address, so the output is stable between calls.
func BuildMeshStatus(st *ipnstate.Status, marker *MeshSessionMarker, now time.Time) MeshStatusReport {
	r := NewMeshStatusReport(marker, now)
	if st == nil {
		r.Tunnel.Detail = MeshTunnelDetailUnavailable
		return r
	}
	r.Tunnel.BackendState = st.BackendState
	r.Tunnel.Up = st.BackendState == "Running"
	r.Tunnel.IPs = addrStrings(st.TailscaleIPs)
	if !r.Tunnel.Up {
		r.Tunnel.Detail = MeshTunnelDetailNotConnected
	}

	selfUser := st.Self
	for _, peer := range st.Peer {
		if peer == nil {
			continue
		}
		if selfUser != nil && selfUser.UserID != 0 && peer.UserID != selfUser.UserID {
			continue
		}
		r.Peers = append(r.Peers, meshPeerFromStatus(st, peer))
	}
	sort.Slice(r.Peers, func(i, j int) bool {
		a, b := r.Peers[i], r.Peers[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return firstOf(a.IPs) < firstOf(b.IPs)
	})
	return r
}

func meshPeerFromStatus(st *ipnstate.Status, peer *ipnstate.PeerStatus) MeshPeerStatus {
	p := MeshPeerStatus{
		Name:    peer.HostName,
		DNSName: peer.DNSName,
		IPs:     addrStrings(peer.TailscaleIPs),
		Online:  peer.Online,
		RxBytes: peer.RxBytes,
		TxBytes: peer.TxBytes,
	}
	if u, ok := st.User[peer.UserID]; ok {
		p.Owner = u.LoginName
	}
	// Relay is the peer's home relay region even while a direct path is in
	// use, so it is reported only when the traffic actually goes through it.
	switch {
	case peer.CurAddr != "":
		p.Path = MeshPathDirect
		p.Endpoint = peer.CurAddr
	case peer.PeerRelay != "":
		p.Path = MeshPathPeerRelay
	case peer.Relay != "":
		p.Path = MeshPathRelay
		p.RelayRegion = peer.Relay
	default:
		p.Path = MeshPathNone
	}
	if !peer.LastHandshake.IsZero() {
		p.LastHandshakeAt = peer.LastHandshake.UTC().Format(time.RFC3339)
	}
	return p
}

func addrStrings(addrs []netip.Addr) []string {
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.String())
	}
	return out
}

func firstOf(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// MeshStatus reads this process's backend status and builds the report.
func (s *NetworkServer) MeshStatus(ctx context.Context, marker *MeshSessionMarker, now time.Time) (MeshStatusReport, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.backend == nil {
		return MeshStatusReport{}, fmt.Errorf("not connected to network")
	}
	st, err := s.backend.Status(ctx)
	if err != nil {
		return MeshStatusReport{}, fmt.Errorf("failed to get status: %w", err)
	}
	return BuildMeshStatus(st, marker, now), nil
}

// GetGlobalMeshStatus builds the report from the global server.
func GetGlobalMeshStatus(ctx context.Context, marker *MeshSessionMarker, now time.Time) (MeshStatusReport, error) {
	s := Global()
	if s == nil {
		return MeshStatusReport{}, fmt.Errorf("not connected to network")
	}
	return s.MeshStatus(ctx, marker, now)
}
