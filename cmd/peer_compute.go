// cmd/peer_compute.go
//
// Production wiring for internal/peercompute (aceteam#16045 S5): the
// in-process caller node modules use for embeddings and short chat completions
// on the owner's own peers. It reuses the verified mesh transport that
// `citadel mesh chat` uses (serviceborrow.NewMeshGateway: same-owner check,
// pinned gateway certificate) and needs no local caller socket, so it works on
// every OS the node runs on.
package cmd

import (
	"context"

	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/peercompute"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

// newPeerComputeCaller builds a peer compute caller over the live mesh. opts
// carries the caller's vector space, chat model and limits; the transport,
// peer list and model discovery are filled in here and any values the caller
// set for them are replaced. gatewayPort <= 0 means the default peer gateway
// port.
func newPeerComputeCaller(opts peercompute.Options, gatewayPort int) (*peercompute.Caller, error) {
	if gatewayPort <= 0 {
		gatewayPort = defaultMeshGatewayPort
	}
	opts.Gateway = serviceborrow.NewMeshGateway(meshTransferResolver, network.Dial, gatewayPort)
	opts.Peers = peerComputePeerIPs
	opts.ChatModels = func(ctx context.Context) ([]mesh.ServedModel, error) {
		selfIP, _ := network.GetGlobalIPv4()
		inv, err := mesh.Discover(ctx, meshPeerLister, network.Dial, mesh.Options{SelfIP: selfIP})
		if err != nil {
			return nil, err
		}
		return inv.Models, nil
	}
	return peercompute.New(opts)
}

// peerComputePeerIPs lists the online mesh peers other than this node. Each is
// still verified as a same-owner peer by the gateway before use.
func peerComputePeerIPs(ctx context.Context) ([]string, error) {
	peers, err := meshPeerLister(ctx)
	if err != nil {
		return nil, err
	}
	selfIP, _ := network.GetGlobalIPv4()
	ips := make([]string, 0, len(peers))
	for _, p := range peers {
		if p.IP == "" || !p.Online || p.IP == selfIP {
			continue
		}
		ips = append(ips, p.IP)
	}
	return ips, nil
}
