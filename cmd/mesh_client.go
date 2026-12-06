// cmd/mesh_client.go
//
// Wiring for mesh chat from this node's side: the caller-node client socket
// (internal/meshclient) and the identity adapters the CLI uses to reach a peer's
// gateway. The socket lets a local process, including a separate quarantined user,
// use a model on another node through THIS node without mesh access of its own.
//
// meshChatEnabledFor decides whether the socket runs at all (deny-by-default: an
// allowlist of local uids in mesh-chat.yaml, read by config.LoadMeshChat, which
// refuses a file another user could edit). startMeshChatClientSocket owns
// starting it from `citadel work`. Everything that touches the network is behind
// the handler passed in, so the lifecycle is tested with a temp dir and a fake.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"syscall"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/meshclient"
	"github.com/aceteam-ai/citadel-cli/internal/meshtransfer"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

// defaultMeshGatewayPort is the gateway's default TLS port (`citadel work
// --gateway-port`).
const defaultMeshGatewayPort = 8443

// meshClientSocketEnv names the socket for a caller whose own node config is not
// readable (a quarantined user).
const meshClientSocketEnv = "CITADEL_MESH_CHAT_SOCKET"

// meshClientSocketPath is where the client socket lives for a node config dir:
// the operator's explicit path, else <dir>/mesh-chat/client.sock.
func meshClientSocketPath(cfgDir string, c *config.MeshChat) string {
	if c != nil && c.ClientSocketPath != "" {
		return c.ClientSocketPath
	}
	return filepath.Join(cfgDir, "mesh-chat", "client.sock")
}

func meshGatewayPortFor(c *config.MeshChat) int {
	if c != nil && c.PeerGatewayPort > 0 {
		return c.PeerGatewayPort
	}
	return defaultMeshGatewayPort
}

// meshTransferResolver adapts network.WhoIsPeer to meshtransfer's resolver.
func meshTransferResolver(ctx context.Context, addr string) (*meshtransfer.PeerIdentity, error) {
	id, err := network.WhoIsPeer(ctx, addr)
	if err != nil {
		return nil, err
	}
	return &meshtransfer.PeerIdentity{
		NodeName:  id.NodeName,
		LoginName: id.LoginName,
		StableID:  id.StableID,
		OwnerID:   id.OwnerID,
		SameOwner: id.SameOwner,
	}, nil
}

// meshPeerLister adapts the mesh peer list for discovery.
func meshPeerLister(ctx context.Context) ([]mesh.Peer, error) {
	peers, err := network.GetGlobalPeers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]mesh.Peer, 0, len(peers))
	for _, p := range peers {
		out = append(out, mesh.Peer{Hostname: p.Hostname, IP: p.IP, Online: p.Online})
	}
	return out, nil
}

// meshIdentify reports a peer's stable id and node name from the coordination
// server (for resolving a stable-id target).
func meshIdentify(ctx context.Context, ip string) (string, string, error) {
	id, err := network.WhoIsPeer(ctx, ip)
	if err != nil {
		return "", "", err
	}
	return id.StableID, id.NodeName, nil
}

// newMeshClientHandler builds the production handler for the client socket.
func newMeshClientHandler(gatewayPort int) http.Handler {
	resolve := func(ctx context.Context, target string) (mesh.Peer, error) {
		selfIP, _ := network.GetGlobalIPv4()
		return mesh.ResolveTarget(ctx, meshPeerLister, target, mesh.ResolveOptions{SelfIP: selfIP, Identify: meshIdentify})
	}
	return meshclient.NewHandler(resolve, serviceborrow.NewMeshGateway(meshTransferResolver, network.Dial, gatewayPort))
}

// meshChatSocketPlan is what the node config says about the client socket.
type meshChatSocketPlan struct {
	Enabled bool
	Path    string
	UIDs    []uint32
	Port    int
	// Reason is why Enabled is false (or why the file was refused); empty when
	// the socket is simply not configured.
	Reason string
}

// planMeshChatSocket reads mesh-chat.yaml from cfgDir. It is pure apart from that
// read, and shared by the worker and `citadel doctor` so they cannot disagree.
func planMeshChatSocket(cfgDir string, supported bool) meshChatSocketPlan {
	cfg, err := config.LoadMeshChat(cfgDir)
	plan := meshChatSocketPlan{Path: meshClientSocketPath(cfgDir, cfg), UIDs: cfg.ClientSocketUIDs, Port: meshGatewayPortFor(cfg)}
	switch {
	case err != nil:
		plan.Reason = err.Error()
	case len(cfg.ClientSocketUIDs) == 0:
		// Not configured: deny by default, nothing to report as a problem.
	case !supported:
		plan.Reason = "the client socket is only supported on Linux"
	default:
		plan.Enabled = true
	}
	return plan
}

// startMeshChatClientSocket starts the client socket when the config enables it.
// It returns a channel that yields Serve's result (nil when not started).
func startMeshChatClientSocket(ctx context.Context, cfgDir string, handler http.Handler, logf func(string, ...any)) <-chan error {
	plan := planMeshChatSocket(cfgDir, meshclient.Supported)
	if !plan.Enabled {
		if plan.Reason != "" {
			logf("mesh chat client socket disabled: %s", plan.Reason)
		}
		return nil
	}
	done := make(chan error, 1)
	go func() {
		err := meshclient.Serve(ctx, meshclient.Config{Path: plan.Path, AllowedUIDs: plan.UIDs, Handler: handler, Logf: logf})
		if err != nil {
			logf("mesh chat client socket stopped: %v", err)
		}
		done <- err
		close(done)
	}()
	return done
}

// resolveMeshClientSocket picks the socket a caller should use: the --socket
// flag, then the environment, then the node's own config (readable only to the
// node's user).
func resolveMeshClientSocket(flagValue string) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if v := os.Getenv(meshClientSocketEnv); v != "" {
		return v, nil
	}
	cfgDir := network.GetNodeConfigDir()
	cfg, _ := config.LoadMeshChat(cfgDir)
	return meshClientSocketPath(cfgDir, cfg), nil
}

// meshChatSocketHint explains a failed connection to the client socket.
func meshChatSocketHint(path string, err error) string {
	if isConnRefused(err) || errors.Is(err, syscall.ENOENT) || errors.Is(err, fs.ErrNotExist) {
		return fmt.Sprintf("No mesh chat client socket at %s. Enable it on the node by listing your user id in client_socket_uids in mesh-chat.yaml, then restart `citadel work`; or point --socket (or %s) at the right path.", path, meshClientSocketEnv)
	}
	return fmt.Sprintf("The node closed the connection at %s. Your user id (%d) is probably not in client_socket_uids in the node's mesh-chat.yaml.", path, os.Getuid())
}

// loadMeshChatQuiet loads the config for its port only; a refused file yields the
// defaults (planMeshChatSocket reports the refusal).
func loadMeshChatQuiet(cfgDir string) *config.MeshChat {
	cfg, _ := config.LoadMeshChat(cfgDir)
	return cfg
}
