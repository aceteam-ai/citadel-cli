package workspaceproxy

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
)

// NodeGuard owns one workspace's proxy socket. Traffic stays held until a
// canary has traversed the container shim and the caller releases the guard.
type NodeGuard struct {
	guard  *browserurl.EgressGuard
	dir    string
	socket string
}

// StartNodeGuard creates an owner-only socket directory beneath a trusted run
// directory. The returned guard is the sole outbound policy and dial point.
func StartNodeGuard(runParent string) (*NodeGuard, error) {
	return StartNodeGuardWithOptions(runParent, browserurl.EgressGuardOptions{})
}

// StartNodeGuardWithOptions is StartNodeGuard with a caller's resolver, dialer
// or interface list. The listener, the initial hold and the public-only address
// policy are always the guard's own.
func StartNodeGuardWithOptions(runParent string, options browserurl.EgressGuardOptions) (_ *NodeGuard, err error) {
	if !filepath.IsAbs(runParent) {
		return nil, errors.New("workspace proxy: run directory must be absolute")
	}
	dir, err := os.MkdirTemp(runParent, "workspace-")
	if err != nil {
		return nil, fmt.Errorf("create workspace proxy directory: %w", err)
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	if err = os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	socket := filepath.Join(dir, "egress.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return nil, fmt.Errorf("create workspace proxy socket: %w", err)
	}
	if err = os.Chmod(socket, 0600); err != nil {
		_ = listener.Close()
		return nil, err
	}
	options.Listener, options.HoldTraffic, options.AllowAllAddresses = listener, true, false
	guard, err := browserurl.StartEgressGuardWithOptions(options)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	return &NodeGuard{guard: guard, dir: dir, socket: socket}, nil
}

func (g *NodeGuard) Socket() string          { return g.socket }
func (g *NodeGuard) Directory() string       { return g.dir }
func (g *NodeGuard) CanaryURL() string       { return g.guard.CanaryURL() }
func (g *NodeGuard) CanarySeen() bool        { return g.guard.CanarySeen() }
func (g *NodeGuard) Failed() <-chan struct{} { return g.guard.Failed() }

// ReleaseAfterCanary is the only way to enable outbound traffic. A canary
// observed at the node proves that the container helper is using this socket.
func (g *NodeGuard) ReleaseAfterCanary() error {
	select {
	case <-g.guard.Failed():
		return errors.New("workspace proxy: guard stopped before release")
	default:
	}
	if !g.guard.CanarySeen() {
		return errors.New("workspace proxy: guard canary not observed")
	}
	g.guard.AllowTraffic()
	return nil
}

// Close stops active connections and removes only this guard's run directory.
func (g *NodeGuard) Close() {
	if g == nil {
		return
	}
	g.guard.Close()
	_ = os.RemoveAll(g.dir)
}
