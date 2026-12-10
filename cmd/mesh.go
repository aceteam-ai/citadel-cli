// cmd/mesh.go
//
// `citadel mesh` — discover and chat with models served by OTHER citadel nodes
// over the mesh (issue #576, Phase 2 of citadel-chat-and-mesh).
//
// This is the thin CLI surface over the standalone internal/mesh discovery +
// routing layer. Chat goes to the peer's node GATEWAY (verified, pinned, metered
// on the serving side), either directly or through the caller node's client
// socket (`--local`, internal/meshclient). It is deliberately NOT `citadel chat` so it composes with, and
// never collides with, Phase 1's local chat REPL (#575) — that command can later
// import internal/mesh to add a remote/peer selection mode using the same
// Inventory/Client this command drives.
package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/meshclient"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
	"github.com/spf13/cobra"
)

var (
	meshPort       int
	meshModelsJSON bool
	meshChatNode   string
	meshChatModel  string
	meshTimeout    int

	meshGatewayPort int
	meshChatLocal   bool
	meshChatSocket  string
)

// meshDiscoverTimeout bounds peer discovery. Individual probes are already
// bounded (~4s) with capped concurrency, so this is only an outer safety net;
// it is kept separate from the chat generation budget so a slow completion is
// never cut short by discovery time.
const meshDiscoverTimeout = 30 * time.Second

var meshCmd = &cobra.Command{
	Use:   "mesh",
	Short: "Discover and chat with models on other nodes over the mesh",
	Long: `Discover the models served by OTHER citadel nodes on the AceTeam Network
(the mesh) and route chat requests to them directly, node-to-node.

Each node publishes its served models at its /status endpoint over the mesh
(served by ` + "`citadel work --gateway`" + `; the same gateway serves chat). ` + "`citadel mesh`" + ` enumerates online peers,
probes each one's /status, and aggregates a fabric-wide model -> node/engine/port
view. Peers that are unreachable (not serving the status endpoint on the mesh)
are skipped gracefully.`,
}

var meshModelsCmd = &cobra.Command{
	Use:   "models",
	Short: "List models served across reachable mesh nodes",
	Long: `Enumerates online peers, probes each node's /status over the mesh, and lists
every served model as a model -> node/engine/port row.

Only OTHER nodes are shown (this node is excluded). Nodes that do not serve the
status endpoint on the mesh (e.g. plain ` + "`citadel work`" + ` without --gateway) are
skipped.`,
	Example: `  # List all models served across the mesh
  citadel mesh models

  # JSON output (includes unreachable nodes and their errors)
  citadel mesh models --json

  # Probe a non-default status port
  citadel mesh models --port 8080`,
	Run: runMeshModels,
}

var meshChatCmd = &cobra.Command{
	Use:   "chat [prompt]",
	Short: "Send a one-shot chat request to a model on another node",
	Long: `Discovers models across the mesh, selects one by --node and/or --model, and
sends a single OpenAI chat-completion request to that node over the mesh,
printing the assistant's reply.

The request goes to the target node's GATEWAY (` + "`citadel work --gateway`" + `), which
routes it by model to the local engine. This node must be in the same account as
the target (its identity and certificate are verified before anything is sent),
and the target meters the call against this node.

This is a minimal, non-interactive surface. Selection rules:
  - If --model uniquely identifies one served model, --node is optional.
  - If a model is served on multiple nodes, use --node (hostname or IP) to pick.
  - If a node serves exactly one model, --model is optional.

If the target does not run the gateway, the request cannot be delivered: start it
there with ` + "`citadel work --gateway`" + `, or pass --gateway-port if it uses another
port.

FROM A PROCESS WITHOUT MESH ACCESS: with --local the request goes to this node's
mesh chat client socket instead, and the node forwards it. Name the target with
--node (a node name or stable id) and the model with --model; no discovery runs
in your process. Your user id must be listed in client_socket_uids in the node's
mesh-chat.yaml. See docs/mesh-chat.md.`,
	Example: `  # Chat with a uniquely-named model anywhere on the mesh
  citadel mesh chat --model Qwen/Qwen2.5-7B "Explain WireGuard in one line"

  # Pick a specific node when a model is served in several places
  citadel mesh chat --node gpu-node-1 --model llama3 "hello"

  # Node serves a single model
  citadel mesh chat --node gpu-node-1 "hello"

  # From a local user with no mesh access, through this node's client socket
  citadel mesh chat --local --node gpu-node-1 --model llama3 "hello"`,
	Args: cobra.MinimumNArgs(1),
	Run:  runMeshChat,
}

// meshDiscover connects to the mesh and runs discovery, returning the aggregated
// inventory. Shared by the models and chat subcommands.
func meshDiscover(ctx context.Context) (*mesh.Inventory, error) {
	if err := ensureNetworkConnected(ctx); err != nil {
		return nil, err
	}

	selfIP, _ := network.GetGlobalIPv4()

	return mesh.Discover(ctx, meshPeerLister, network.Dial, mesh.Options{
		Port:   meshPort,
		SelfIP: selfIP,
	})
}

func runMeshModels(cmd *cobra.Command, args []string) {
	ctx, cancel := context.WithTimeout(context.Background(), meshDiscoverTimeout)
	defer cancel()

	inv, err := meshDiscover(ctx)
	if err != nil {
		badColor.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	if meshModelsJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(inv); err != nil {
			badColor.Fprintf(os.Stderr, "Failed to encode JSON: %v\n", err)
			os.Exit(1)
		}
		return
	}
	writeMeshProbeErrors(os.Stderr, inv)

	if len(inv.Models) == 0 {
		fmt.Println("No models found on reachable mesh nodes.")
		reachable := 0
		for _, n := range inv.Nodes {
			if n.Reachable {
				reachable++
			}
		}
		fmt.Printf("(%d peer(s) probed, %d reachable)\n", len(inv.Nodes), reachable)
		fmt.Println("Nodes must serve the status endpoint on the mesh (run 'citadel work --gateway').")
		return
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	fmt.Fprintln(w, "MODEL\tNODE\tENGINE\tADDRESS")
	fmt.Fprintln(w, "-----\t----\t------\t-------")
	for _, m := range inv.Models {
		engine := m.Engine
		if engine == "" {
			engine = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s:%d\n", m.Model, m.Hostname, engine, m.IP, m.Port)
	}
	w.Flush()

	fmt.Printf("\n%d model(s) across %d reachable node(s).\n", len(inv.Models), countReachable(inv))
}

func countReachable(inv *mesh.Inventory) int {
	n := 0
	for _, node := range inv.Nodes {
		if node.Reachable {
			n++
		}
	}
	return n
}

func writeMeshProbeErrors(w io.Writer, inv *mesh.Inventory) {
	for _, node := range inv.Nodes {
		if node.Error != "" {
			fmt.Fprintf(w, "%s (%s): %s\n", node.Hostname, node.IP, node.Error)
		}
	}
}

func runMeshChat(cmd *cobra.Command, args []string) {
	prompt := strings.Join(args, " ")

	if meshChatLocal {
		runMeshChatLocal(prompt)
		return
	}

	// Discovery and generation get SEPARATE budgets: a slow completion must not
	// be cut short because peer discovery ate into a single shared deadline.
	discCtx, discCancel := context.WithTimeout(context.Background(), meshDiscoverTimeout)
	inv, err := meshDiscover(discCtx)
	discCancel()
	if err != nil {
		badColor.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	target, err := inv.FindModel(meshChatNode, meshChatModel)
	if err != nil {
		badColor.Fprintf(os.Stderr, "Error: %v\n", err)
		writeMeshProbeErrors(os.Stderr, inv)
		if len(inv.Models) > 0 {
			fmt.Fprintln(os.Stderr, "\nAvailable models:")
			for _, m := range inv.Models {
				fmt.Fprintf(os.Stderr, "  - %s on %s (%s)\n", m.Model, m.Hostname, m.IP)
			}
		}
		os.Exit(1)
	}

	warnColor.Fprintf(os.Stderr, "→ %s on %s (%s, gateway port %d)\n", target.Model, target.Hostname, target.IP, meshGatewayPort)

	body, err := mesh.BuildChatRequest(target.Model, prompt, false)
	if err != nil {
		badColor.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// Verify the peer and pin its gateway certificate before sending anything.
	connCtx, connCancel := context.WithTimeout(context.Background(), 15*time.Second)
	pc, err := serviceborrow.NewMeshGateway(meshTransferResolver, network.Dial, meshGatewayPort).Connect(connCtx, target.IP)
	connCancel()
	if err != nil {
		badColor.Fprintf(os.Stderr, "Could not reach %s's gateway: %v\n", target.Hostname, err)
		warnColor.Fprintln(os.Stderr, "\n"+meshChatGatewayHint(target.Hostname, meshGatewayPort, err))
		os.Exit(1)
	}

	chatCtx, chatCancel := context.WithTimeout(context.Background(), time.Duration(meshTimeout)*time.Second)
	defer chatCancel()

	resp, err := mesh.PostChat(chatCtx, pc.HTTP, pc.BaseURL, mesh.ChatEndpointPath, body)
	if err != nil {
		badColor.Fprintf(os.Stderr, "Request failed: %v\n", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	printMeshChatReply(resp)
}

// printMeshChatReply prints the assistant's reply, or the refusal the gateway
// sent. It exits non-zero on a non-200.
func printMeshChatReply(resp *http.Response) {
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		badColor.Fprintf(os.Stderr, "Gateway returned %d: %s\n", resp.StatusCode, string(respBody))
		os.Exit(1)
	}
	reply, err := extractAssistantReply(respBody)
	if err != nil {
		// Fall back to raw JSON so the user still sees the engine's output.
		fmt.Println(string(respBody))
		return
	}
	fmt.Println(reply)
}

// runMeshChatLocal sends the request through this node's client socket. No mesh
// connection, discovery or credential is involved in this process.
func runMeshChatLocal(prompt string) {
	if meshChatNode == "" || meshChatModel == "" {
		badColor.Fprintln(os.Stderr, "Error: --local needs both --node (a node name or stable id) and --model")
		os.Exit(1)
	}
	path, err := resolveMeshClientSocket(meshChatSocket)
	if err != nil {
		badColor.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(meshTimeout)*time.Second)
	defer cancel()
	resp, err := doMeshChatLocal(ctx, path, meshChatNode, meshChatModel, prompt)
	if err != nil {
		badColor.Fprintf(os.Stderr, "Request failed: %v\n", err)
		warnColor.Fprintln(os.Stderr, "\n"+meshChatSocketHint(path, err))
		os.Exit(1)
	}
	defer resp.Body.Close()
	printMeshChatReply(resp)
}

// doMeshChatLocal posts one chat request to the client socket at path, naming
// the target node. It sends no credential: the node is the caller.
func doMeshChatLocal(ctx context.Context, path, node, model, prompt string) (*http.Response, error) {
	body, err := mesh.BuildChatRequest(model, prompt, false)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, meshclient.BaseURL+mesh.ChatEndpointPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(meshclient.TargetHeader, node)
	return meshclient.NewHTTPClient(path).Do(req)
}

// meshChatGatewayHint explains why a peer's gateway could not be reached. A
// refused connection or a failed TLS handshake means nothing is serving the
// gateway on that port; an identity failure is reported as-is.
func meshChatGatewayHint(host string, port int, err error) string {
	msg := strings.ToLower(err.Error())
	if isConnRefused(err) || strings.Contains(msg, "tls handshake") || strings.Contains(msg, "dial status endpoint") || strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") {
		return fmt.Sprintf("%s does not appear to run the node gateway on port %d. Chat is served by the gateway: start it there with `citadel work --gateway` (or pass --gateway-port if it uses another port). Model discovery alone does not need it.", host, port)
	}
	return fmt.Sprintf("%s was not accepted as a verified peer (same account, with a stable device id and owner id is required before chat is sent).", host)
}

// isConnRefused reports whether err is a connection-refused dial failure, the
// expected outcome when a discovered engine port is not exposed on the mesh.
func isConnRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "connection refused")
}

// extractAssistantReply pulls the assistant message content out of an OpenAI
// chat-completions response.
func extractAssistantReply(body []byte) (string, error) {
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("no choices in response")
	}
	return parsed.Choices[0].Message.Content, nil
}

func init() {
	rootCmd.AddCommand(meshCmd)
	meshCmd.AddCommand(meshModelsCmd)
	meshCmd.AddCommand(meshChatCmd)

	meshCmd.PersistentFlags().IntVar(&meshPort, "port", mesh.DefaultStatusPort, "Peer status endpoint port to probe over the mesh")

	meshModelsCmd.Flags().BoolVar(&meshModelsJSON, "json", false, "Output in JSON format (includes unreachable nodes)")

	meshChatCmd.Flags().StringVar(&meshChatNode, "node", "", "Target node hostname or mesh IP (with --local: a node name or stable id)")
	meshChatCmd.Flags().StringVar(&meshChatModel, "model", "", "Model to chat with")
	meshChatCmd.Flags().IntVar(&meshTimeout, "timeout", 120, "Chat generation timeout in seconds")
	meshChatCmd.Flags().IntVar(&meshGatewayPort, "gateway-port", defaultMeshGatewayPort, "Port the target node's gateway listens on (its --gateway-port)")
	meshChatCmd.Flags().BoolVar(&meshChatLocal, "local", false, "Send through this node's mesh chat client socket (no mesh access needed in this process)")
	meshChatCmd.Flags().StringVar(&meshChatSocket, "socket", "", "Client socket path for --local (default: $"+meshClientSocketEnv+", then the node's configured path)")
}
