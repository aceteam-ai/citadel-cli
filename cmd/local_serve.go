// cmd/local_serve.go
//
// `citadel local serve`: the long-lived local co-browse owner (aceteam#13503
// S8, first slice). It claims the per-user owner lock at startup, holds the
// co-browse runtime, and serves the local MCP tools to each `citadel local mcp`
// that connects over the per-user endpoint (internal/localipc). A harness
// restart only ends its relay process, so browser sessions survive it.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/localcobrowse"
	"github.com/aceteam-ai/citadel-cli/internal/localipc"
	"github.com/spf13/cobra"
)

var localServeCmd = &cobra.Command{
	Use:   "serve",
	Short: "Keep local co-browse running for every agent app on this computer",
	Long: `Runs the local co-browse owner in the foreground until you stop it (Ctrl-C).
While it runs, each "citadel local mcp" that an agent app starts connects to it
instead of starting its own browser, so browser sessions survive restarting the
agent app. Only processes running as your own account can connect. It makes no
network calls of its own and never updates itself.`,
	Args: cobra.NoArgs,
	RunE: runLocalServe,
}

func init() {
	localCmd.AddCommand(localServeCmd)
}

// localIPCListen and localIPCDial open the per-user endpoint. Vars so tests
// can substitute them.
var (
	localIPCListen = localipc.Listen
	localIPCDial   = localipc.Dial
)

// localServeDialTimeout bounds how long `citadel local mcp` looks for a serve.
const localServeDialTimeout = 2 * time.Second

func runLocalServe(cmd *cobra.Command, args []string) error {
	debugToStderr = true
	opts := localCobrowseOptions{ownerDir: localStateDir, viewer: true, nodePermissions: viewerNodePermissions()}
	if localE2EHook != nil {
		localE2EHook(&opts)
	}
	rt := newLocalCobrowseRuntime(opts)
	defer rt.close()
	// The owner lock comes first: it refuses a second owner on this account
	// (another serve, or a `citadel local mcp` already running co-browse
	// itself), and holding it is what lets Listen replace a stale socket.
	if err := rt.svc.ClaimOwner(); err != nil {
		return err
	}
	ln, err := localIPCListen(localStateDir())
	if err != nil {
		return err
	}
	defer ln.Close()
	handleLocalCobrowseSignals(rt)

	deps := realLocalMCPDeps()
	deps.cobrowse = rt
	tools := newLocalMCPTools(deps)
	fmt.Fprintln(os.Stderr, "Citadel local serve: co-browse is running for agent apps on this account. Press Ctrl-C to stop it.")
	return serveLocalMCP(context.Background(), ln, func(c net.Conn) *mcpBridge {
		return newLocalOnlyBridge(tools, rt, c, c, nil)
	})
}

// serveLocalMCP runs one local-only bridge per connection until ctx ends or
// the listener fails. Every bridge shares the one runtime, so sessions
// outlive the connection that started them.
func serveLocalMCP(ctx context.Context, ln net.Listener, newBridge func(net.Conn) *mcpBridge) error {
	var stopped atomic.Bool
	go func() {
		<-ctx.Done()
		stopped.Store(true)
		_ = ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if stopped.Load() || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go func() {
			defer c.Close()
			if err := newBridge(c).run(); err != nil {
				Debug("local serve: connection ended: %v", err)
			}
		}()
	}
}

// errLocalServeGone is what the relay returns when the serve process closes
// the connection while the agent app is still connected.
var errLocalServeGone = errors.New("citadel local serve stopped; restart it (or close it to let this agent app run co-browse itself) and reconnect")

// relayToLocalServe connects to this account's `citadel local serve` and
// relays until either side ends. relayed is false only when no serve is
// listening (localipc.ErrNotServing); any other dial failure is returned as a
// refusal.
func relayToLocalServe(in io.Reader, out io.Writer) (relayed bool, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), localServeDialTimeout)
	conn, err := localIPCDial(ctx, localStateDir())
	cancel()
	if errors.Is(err, localipc.ErrNotServing) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("refusing the local serve endpoint: %w", err)
	}
	if err := checkRelayEnvironment(localStateDir(), os.Getenv("CITADEL_LOCAL_UPLOADS")); err != nil {
		_ = conn.Close()
		return false, err
	}
	if os.Getenv("CITADEL_WORKSPACE") != "" {
		fmt.Fprintln(os.Stderr, "Warning: CITADEL_WORKSPACE is ignored here; the file tools use the workspace citadel local serve was started with.")
	}
	fmt.Fprintln(os.Stderr, "Citadel local mode: connected to the running citadel local serve; browser sessions live there.")
	return true, relayLocalMCP(in, out, conn)
}

// checkRelayEnvironment refuses to relay when this process's environment turns
// uploads off but the saved setting, which the serve rereads, does not. The
// serve keeps its own startup environment, so relaying would silently lose the
// opt-out.
func checkRelayEnvironment(stateDir, uploads string) error {
	if localcobrowse.NewUploadSettings(stateDir, uploads).Status().Enabled ||
		!localcobrowse.NewUploadSettings(stateDir, "").Status().Enabled {
		return nil
	}
	return errors.New("CITADEL_LOCAL_UPLOADS turns uploads off for this agent app, but the running citadel local serve does not read it; run `citadel local config uploads off` to turn them off for every agent app, or stop the serve")
}

// relayLocalMCP copies MCP lines between the harness (in, out) and the serve
// connection. When the harness closes stdin, the write side is half-closed so
// the serve answers what is still in flight before the relay returns.
func relayLocalMCP(in io.Reader, out io.Writer, conn net.Conn) error {
	up := make(chan error, 1)
	down := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, in)
		up <- err
	}()
	go func() {
		_, err := io.Copy(out, conn)
		down <- err
	}()
	select {
	case <-down:
		_ = conn.Close()
		return errLocalServeGone
	case <-up:
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok && cw.CloseWrite() == nil {
		<-down
	}
	_ = conn.Close()
	return nil
}
