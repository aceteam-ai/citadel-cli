package cmd

import (
	"net/netip"

	"github.com/aceteam-ai/citadel-cli/internal/egressrelay"
	"github.com/aceteam-ai/citadel-cli/services"
)

// egressRelayOwnGuard is the egress relay's own-service guard (citadel #2262).
// The relay may be told to CONNECT to this node itself, and the node's own
// listeners (gateway, status, control, terminal, managed engines, ...) trust a
// loopback or same-node source as the node's own process: no mesh-identity gate,
// no metering. allow_lan only widens which LAN/mesh hosts the relay reaches; it
// must never let a peer originate that source, so this guard applies in both
// modes.
//
// Port is egressRelayOwnPort and Addr is platformLocalAddress, the same
// own-address rule the expose and platform exposure relays use: loopback,
// unspecified, any interface address and the node's mesh addresses, failing
// closed when they cannot be listed.
func egressRelayOwnGuard() egressrelay.OwnGuard {
	return egressrelay.OwnGuard{
		Port: egressRelayOwnPort,
		Addr: func(addr netip.Addr) (bool, error) { return platformLocalAddress(addr) },
	}
}

// egressRelayOwnPort decides whether port is one this node serves itself. It is
// a superset of ownServerPort (control, live gateway and status, or the running
// command's flags), which stays as it is for the exposure relays. It adds:
//   - the terminal, VNC bridge and embedding upstreams the gateway proxies to,
//     from the running work command's flags or, for a separate process such as
//     `citadel egress-relay serve`, the gateway facts file;
//   - services.LaneUnavailableHostPort, the authority for citadel's reserved
//     listeners, managed engine and module ports and the ranges it allocates
//     catalog apps, hosted-app pods and instances from.
//
// Unauthenticated loopback engine ports are covered by the last item. A port
// outside this set is not a node-own service as far as the relay can tell.
func egressRelayOwnPort(port int) bool {
	if port < 1 || port > 65535 {
		return false
	}
	if ownServerPort(port) {
		return true
	}
	if _, reserved := services.LaneUnavailableHostPort(port); reserved {
		return true
	}
	if ownServerCommand == "work" {
		if port == workTerminalPort || port == workGatewayVNC || port == workGatewayEmbedding {
			return true
		}
	}
	if f, ok := readGatewayFacts(); ok {
		for _, p := range []int{f.Port, f.StatusPort, f.ControlPort, f.TerminalPort, f.VNCPort, f.EmbeddingPort} {
			if p > 0 && port == p {
				return true
			}
		}
	}
	return false
}
