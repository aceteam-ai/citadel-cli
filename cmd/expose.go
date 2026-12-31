// cmd/expose.go
package cmd

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/services"
	"github.com/spf13/cobra"
)

var (
	exposeService string
	exposeList    bool
	exposeRemove  bool
	exposePeers   bool
	exposeCheck   bool
)

// Known service ports. vllm/llamacpp use the citadel-owned host ports
// (services/ports.go) so the URLs shown to the operator match what the
// containers actually publish.
var servicePorts = map[string]int{
	"vllm":       services.VLLMHostPort,
	"ollama":     11434,
	"llamacpp":   services.LlamacppHostPort,
	"llamampere": services.LlamAmpereHostPort,
	// wechat is the per-person WeChat REST API (WeChatFerry on a Windows VM) on
	// its own :8000; the map is keyed by name so it coexists with the others.
	"wechat": 8000,
}

var exposeCmd = &cobra.Command{
	Use:   "expose [port]",
	Short: "Show access information for this node and network peers",
	Long: `Shows network access information for this node and services on the AceTeam Network.

Without arguments, displays this node's network IP and common service URLs.
Use --peers to see services available on other nodes in your network.
Use --check to verify that services are actually reachable.`,
	Example: `  # Show this node's access info (network IP and common service URLs)
  citadel expose

  # Show services available on all peers
  citadel expose --peers

  # Show this node's services and verify they're reachable
  citadel expose --check

  # Show peer services with reachability check
  citadel expose --peers --check`,
	Args: cobra.MaximumNArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		// Handle --list flag (deprecated, same as no args)
		if exposeList {
			listExposedPorts()
			return
		}

		// Handle --remove flag (legacy)
		if exposeRemove {
			if len(args) == 0 && exposeService == "" {
				fmt.Fprintln(os.Stderr, "Error: specify a port or --service to remove")
				os.Exit(1)
			}
			port := getExposePort(args)
			removeExposedPort(port)
			return
		}

		// Handle --peers flag
		if exposePeers {
			showPeerServices()
			return
		}

		// Handle --check flag (with or without --peers)
		if exposeCheck {
			showAccessInfoWithCheck()
			return
		}

		// If no args and no service, show access info
		if len(args) == 0 && exposeService == "" {
			showAccessInfo()
			return
		}

		// Expose a port (legacy behavior)
		port := getExposePort(args)
		exposePort(port)
	},
}

func getExposePort(args []string) int {
	// If service flag is set, use service port
	if exposeService != "" {
		port, ok := servicePorts[exposeService]
		if !ok {
			fmt.Fprintf(os.Stderr, "Error: unknown service '%s'\n", exposeService)
			fmt.Fprintln(os.Stderr, "Known services: vllm, ollama, llamacpp, llamampere, wechat")
			os.Exit(1)
		}
		return port
	}

	// Otherwise parse port from args
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "Error: specify a port number")
		os.Exit(1)
	}

	port, err := strconv.Atoi(args[0])
	if err != nil || port < 1 || port > 65535 {
		fmt.Fprintf(os.Stderr, "Error: invalid port number '%s'\n", args[0])
		os.Exit(1)
	}
	return port
}

func showAccessInfo() {
	fmt.Println("Network Access Information")
	fmt.Println("==========================")
	fmt.Println()

	// Check if connected
	if !network.HasState() {
		fmt.Fprintln(os.Stderr, "Error: not connected to AceTeam Network")
		fmt.Fprintln(os.Stderr, "Run 'citadel login' to connect first")
		os.Exit(1)
	}

	// Get network status
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	status, err := network.GetGlobalStatus(ctx)
	if err != nil || !status.Connected {
		fmt.Fprintln(os.Stderr, "Error: not connected to AceTeam Network")
		fmt.Fprintln(os.Stderr, "Run 'citadel login' to connect first")
		os.Exit(1)
	}

	// Display access info
	if status.IPv4 != "" {
		fmt.Printf("Network IP:  %s\n", status.IPv4)
	}
	if status.Hostname != "" {
		fmt.Printf("Hostname:    %s\n", status.Hostname)
	}
	fmt.Println()

	// Show known service ports
	fmt.Println("Common Service Ports:")
	for name, port := range servicePorts {
		if status.IPv4 != "" {
			fmt.Printf("  %s: http://%s:%d\n", name, status.IPv4, port)
		}
	}
	fmt.Println()
	fmt.Println("Services are accessible via your Network IP when running.")
}

func exposePort(port int) {
	fmt.Printf("Port exposure via this command is not yet implemented.\n\n")
	fmt.Println("Your services are accessible via your network IP when connected.")
	fmt.Println("Run 'citadel expose' (without arguments) to see your access URLs.")
}

func removeExposedPort(port int) {
	fmt.Printf("Port %d exposure removal is not yet implemented.\n", port)
	fmt.Println("Services are directly accessible via network IP - no explicit exposure needed.")
}

func listExposedPorts() {
	fmt.Println("Port exposure listing is not yet implemented.")
	fmt.Println("Services are directly accessible via network IP when running.")
	fmt.Println("Run 'citadel expose' to see your access URLs.")
}

// showPeerServices displays services available on all network peers.
func showPeerServices() {
	fmt.Println("Peer Services on AceTeam Network")
	fmt.Println("=================================")
	fmt.Println()

	// Ensure network connection
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := ensureNetworkConnected(ctx); err != nil {
		badColor.Println(err)
		os.Exit(1)
	}

	// Get our own IP to filter ourselves out
	myIP, _ := network.GetGlobalIPv4()

	// Get peers
	peers, err := network.GetGlobalPeers(ctx)
	if err != nil {
		badColor.Printf("Failed to get peers: %v\n", err)
		os.Exit(1)
	}

	// Filter to other online peers
	var onlinePeers []network.PeerInfo
	for _, peer := range peers {
		if peer.IP != "" && peer.IP != myIP {
			onlinePeers = append(onlinePeers, peer)
		}
	}

	if len(onlinePeers) == 0 {
		fmt.Println("No other peers found on the network.")
		return
	}

	for _, peer := range onlinePeers {
		statusIcon := "⚫"
		if peer.Online {
			statusIcon = goodColor.Sprint("🟢")
		}

		fmt.Printf("%s %s (%s)\n", statusIcon, peer.Hostname, peer.IP)

		if peer.Online {
			// Show potential service URLs
			for name, port := range servicePorts {
				fmt.Printf("     %s: http://%s:%d\n", name, peer.IP, port)
			}

			// Show proxy hint
			fmt.Printf("     Use: citadel proxy <local-port> %s:<port>\n", peer.Hostname)
		} else {
			fmt.Println("     (offline)")
		}
		fmt.Println()
	}

	fmt.Println("Tip: Use 'citadel expose --peers --check' to verify service reachability.")
}

// showAccessInfoWithCheck shows access info and verifies service connectivity.
func showAccessInfoWithCheck() {
	fmt.Println("Service Reachability Check")
	fmt.Println("==========================")
	fmt.Println()

	// Ensure network connection
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := ensureNetworkConnected(ctx); err != nil {
		badColor.Println(err)
		os.Exit(1)
	}

	// Get network status
	status, err := network.GetGlobalStatus(ctx)
	if err != nil || !status.Connected {
		badColor.Println("Not connected to AceTeam Network")
		os.Exit(1)
	}

	// Display our info
	fmt.Printf("This Node: %s (%s)\n\n", status.Hostname, status.IPv4)

	// If --peers is also set, check peer services
	if exposePeers {
		checkPeerServices()
	} else {
		// Check local services. These are OWN-NODE checks: probe loopback,
		// not this node's own mesh IP (see checkServicePort's doc comment
		// for why the mesh dial is a false negative here).
		fmt.Println("Checking local service ports...")
		for name, port := range servicePorts {
			checkServicePort(status.IPv4, port, name, true)
		}
	}
}

// checkPeerServices checks connectivity to services on all peers.
func checkPeerServices() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	myIP, _ := network.GetGlobalIPv4()
	peers, err := network.GetGlobalPeers(ctx)
	if err != nil {
		badColor.Printf("Failed to get peers: %v\n", err)
		return
	}

	for _, peer := range peers {
		if peer.IP == "" || peer.IP == myIP || !peer.Online {
			continue
		}

		fmt.Printf("\n%s (%s):\n", peer.Hostname, peer.IP)
		for name, port := range servicePorts {
			checkServicePort(peer.IP, port, name, false)
		}
	}
}

// serviceCheckTarget is the resolved address/dial-strategy for a single
// `expose --check` probe.
type serviceCheckTarget struct {
	// Addr is the host:port to dial.
	Addr string
	// UseMesh selects the dial mechanism: true dials over the AceTeam
	// Network (network.Dial, for a peer's mesh IP); false dials plain
	// loopback (net.Dialer, for this node's own services).
	UseMesh bool
}

// resolveServiceCheckTarget decides how `expose --check` should reach a
// service. This is the fix for citadel-cli#429 Part 2: userspace tsnet
// cannot dial this node's OWN mesh IP back to a host-bound docker-proxy
// socket on the same machine (a known tsnet self-dial artifact), so a
// perfectly healthy own-node service was reported unreachable. Own-node
// checks must therefore probe loopback (127.0.0.1) directly rather than
// going out over the mesh to reach themselves. Peer checks are unaffected
// and must keep dialing the peer's actual mesh IP via network.Dial.
func resolveServiceCheckTarget(isOwnNode bool, ip string, port int) serviceCheckTarget {
	if isOwnNode {
		return serviceCheckTarget{
			Addr:    fmt.Sprintf("127.0.0.1:%d", port),
			UseMesh: false,
		}
	}
	return serviceCheckTarget{
		Addr:    fmt.Sprintf("%s:%d", ip, port),
		UseMesh: true,
	}
}

// checkServicePort attempts to connect to a port and reports success/failure.
// isOwnNode selects the dial target/mechanism via resolveServiceCheckTarget:
// true for this node's own services (loopback), false for a peer's services
// (mesh dial via network.Dial).
func checkServicePort(ip string, port int, serviceName string, isOwnNode bool) {
	target := resolveServiceCheckTarget(isOwnNode, ip, port)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var conn net.Conn
	var err error
	if target.UseMesh {
		conn, err = network.Dial(ctx, "tcp", target.Addr)
	} else {
		var d net.Dialer
		conn, err = d.DialContext(ctx, "tcp", target.Addr)
	}
	if err != nil {
		badColor.Printf("  %s (:%d): ❌ unreachable\n", serviceName, port)
		return
	}
	conn.Close()
	goodColor.Printf("  %s (:%d): ✅ reachable\n", serviceName, port)
}

func init() {
	rootCmd.AddCommand(exposeCmd)
	exposeCmd.Flags().StringVar(&exposeService, "service", "", "Show access info for a known service (vllm, ollama, llamacpp, llamampere, wechat)")
	exposeCmd.Flags().BoolVar(&exposePeers, "peers", false, "Show services available on all network peers")
	exposeCmd.Flags().BoolVar(&exposeCheck, "check", false, "Verify service reachability (can combine with --peers)")
	exposeCmd.Flags().BoolVar(&exposeList, "list", false, "List currently exposed ports (deprecated)")
	exposeCmd.Flags().BoolVar(&exposeRemove, "remove", false, "Stop exposing a port (deprecated)")
	exposeCmd.Flags().MarkHidden("list")
	exposeCmd.Flags().MarkHidden("remove")
}
