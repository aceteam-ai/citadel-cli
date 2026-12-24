// internal/network/server.go
// Core AceTeam Network connection wrapper, backed by a pluggable Backend
// (userspace tsnet today; machine-wide TUN under issue #643).
package network

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
)

// logf is a package-level settable logger for diagnostic output.
// Defaults to no-op. Wire it from cmd via SetLogf to route messages
// through the Debug/Log infrastructure (which respects --debug).
var logf = func(format string, args ...any) {}

// logfSet records whether SetLogf has installed a real logger. It exists so the
// wiring can be asserted in a test: a no-op logf is indistinguishable from a
// working one at every call site, which is precisely how #643 lost hours to
// diagnostics that were being generated and discarded.
var logfSet bool

// SetLogf sets the package-level diagnostic logger. Pass cmd.Debug or
// cmd.Log to route network-layer messages through the CLI's log infra.
// Must be called before any Connect / VerifyOrReconnect calls.
//
// The CLI wires this ONCE, in rootCmd's PersistentPreRun (cmd/root.go), so
// every command that brings up the network gets engine diagnostics without
// having to remember. Do not add per-command calls -- see #662 for why the
// per-command approach failed.
func SetLogf(fn func(string, ...any)) {
	if fn != nil {
		logf = fn
		logfSet = true
	}
}

// LogfConfigured reports whether a real diagnostic logger has been installed.
// Intended for wiring assertions, not for control flow.
func LogfConfigured() bool { return logfSet }

// NetworkServer wraps a mesh Backend with AceTeam-specific functionality.
type NetworkServer struct {
	backend    Backend
	mode       BackendMode
	controlURL string
	hostname   string
	stateDir   string

	// releaseLock deregisters this process from the userspace holder set.
	// Nil for the attached backend, which starts no endpoint of its own.
	releaseLock func()

	forceLogin bool

	mu        sync.RWMutex
	connected bool

	// startMu serializes Redial and Reauth. Both end in the backend's Start,
	// and concurrent Start calls race: the loser can shut down the control
	// client the winner just started, discarding a freshly applied authkey.
	// The healer's Try variants take it with TryLock and give up when it is
	// busy. Once a Start is running its goroutine holds startMu until the
	// backend really returns, so a hung TUN Start (which takes no context)
	// blocks later starts but never the caller's tick.
	startMu sync.Mutex

	// reauthMu guards reauthPendingUntil, the end of the window after a
	// successful Reauth during which a Redial would restart the control
	// client and discard the still-connecting authkey login. It is a
	// separate lock so status readers never wait behind startMu.
	reauthMu           sync.Mutex
	reauthPendingUntil time.Time

	// now is a test seam for the reauth window. Nil means time.Now.
	now func() time.Time
}

// errMeshStartBusy is returned by TryRedial/TryReauth when another Start is
// already in flight. The healer treats it as "no recovery this tick" rather
// than waiting behind a call it cannot bound.
var errMeshStartBusy = errors.New("mesh backend start already in progress")

// errMeshReauthPending is returned by Redial/TryRedial while a just-applied
// authkey login may still be in flight. Re-dialing would restart the control
// client and discard the login, and the healer's one-key-per-streak guard
// would then block a retry.
var errMeshReauthPending = errors.New("mesh authkey login may still be in flight")

// Mode reports which transport this server ended up on. Commands print it so
// a user can tell machine-wide mode from userspace at a glance.
func (s *NetworkServer) Mode() BackendMode {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mode
}

// releaseStateLock is safe to call with no lock held. Callers must hold s.mu.
func (s *NetworkServer) releaseStateLock() {
	if s.releaseLock != nil {
		s.releaseLock()
		s.releaseLock = nil
	}
}

// SuppressLogs disables all tsnet/tailscale log output.
// Call this before starting a TUI to prevent log messages from corrupting the display.
func SuppressLogs() {
	log.SetOutput(io.Discard)
}

// ServerConfig holds configuration for creating a NetworkServer.
type ServerConfig struct {
	// Hostname is the name this node will have on the network
	Hostname string

	// ControlURL is the Headscale/Nexus coordination server URL
	ControlURL string

	// StateDir is where tsnet stores its state (keys, etc.)
	// If empty, uses GetStateDir()
	StateDir string

	// Ephemeral makes this node ephemeral (removed when disconnected)
	Ephemeral bool

	// AuthKey is a pre-authorized key for non-interactive login
	AuthKey string

	// ForceLogin makes the single Start of this server use AuthKey even when
	// saved state exists. tsnet otherwise ignores the key unless the node
	// needs login, so a node that kept its state would resume its old
	// registration. Only enrollment of a fresh grant sets it.
	ForceLogin bool
}

// NewServer creates a new NetworkServer with the given configuration.
// The server is not connected until Connect() is called.
func NewServer(config ServerConfig) *NetworkServer {
	stateDir := config.StateDir
	if stateDir == "" {
		stateDir = GetStateDir()
	}

	return &NetworkServer{
		controlURL: config.ControlURL,
		hostname:   config.Hostname,
		stateDir:   stateDir,
		forceLogin: config.ForceLogin,
	}
}

// Connect establishes the network connection.
// If authKey is provided, it's used for authentication.
// Otherwise, interactive authentication is required (device auth flow).
func (s *NetworkServer) Connect(ctx context.Context, authKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.connected && s.backend != nil {
		return nil // Already connected
	}

	// Ensure state directory exists
	if _, err := EnsureStateDir(); err != nil {
		return fmt.Errorf("failed to create state directory: %w", err)
	}

	// Suppress tsnet's internal logging (uses Go's standard log package)
	origOutput := log.Writer()
	log.SetOutput(io.Discard)
	defer log.SetOutput(origOutput)

	// Pick the transport. On a host where `citadel up` already holds the mesh
	// this attaches to it rather than starting a second WireGuard endpoint on
	// the same node key; otherwise it takes the state-dir lock and runs
	// unprivileged tsnet, exactly as before. See SelectBackend.
	mode, err := selectClientBackend(s.stateDir, preferWorkerSession.Load())
	if err != nil {
		return err
	}

	if err := s.checkForceLoginMode(mode); err != nil {
		return err
	}

	switch mode {
	case ModeAttached:
		s.backend = newAttachedBackend(LocalAPISocketPath(s.stateDir))
	case ModeWorkerSession:
		// Rides the running worker's tsnet; writes nothing in its state dir.
		s.backend = newWorkerSessionBackend(s.stateDir)
	default:
		// Record this process so `citadel up` can refuse to start alongside
		// it. Purely advisory — it never blocks the userspace path.
		s.releaseLock = registerUserspaceHolder(s.stateDir)
		s.backend = newUserspaceBackend(ServerConfig{
			Hostname:   s.hostname,
			ControlURL: s.controlURL,
			ForceLogin: s.forceLogin,
		}, s.stateDir, authKey)
	}
	s.mode = mode

	if err := s.backend.Up(ctx); err != nil {
		s.backend = nil
		s.releaseStateLock()
		return err
	}

	// Wait for connection to be established
	if err := s.waitForConnection(ctx); err != nil {
		s.backend.Close()
		s.backend = nil
		s.releaseStateLock()
		return err
	}

	// Fix state file ownership after tsnet has written its initial state.
	// When login runs as root (sudo or systemd), tsnet creates state files
	// owned by root. The worker process runs as a non-root user and needs
	// to read these files. See issue #176. A worker-session client wrote
	// nothing and must not touch the worker's files.
	if mode != ModeWorkerSession {
		FixStatePermissions()
	}

	s.connected = true
	return nil
}

// checkForceLoginMode refuses a forced login on a backend that cannot honor it.
// An attached backend rides a running `citadel up` and ignores the auth key.
func (s *NetworkServer) checkForceLoginMode(mode BackendMode) error {
	if s.forceLogin && mode == ModeAttached {
		return fmt.Errorf("a running 'citadel up' holds the mesh and ignores the new registration key; stop 'citadel up' first")
	}
	return nil
}

// waitForConnection waits for the network connection to be established.
// Logs BackendState transitions via the package-level logf so callers
// can diagnose hangs (e.g. stuck in "NeedsLogin" with stale keys).
func (s *NetworkServer) waitForConnection(ctx context.Context) error {
	// Create a timeout context if one isn't already set
	timeoutCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	// Poll for connection status
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	lastState := ""
	for {
		select {
		case <-timeoutCtx.Done():
			logf("vpn: timed out waiting for connection (last state: %s)", lastState)
			return fmt.Errorf("timeout waiting for network connection")
		case <-ticker.C:
			status, err := s.backend.Status(timeoutCtx)
			if err != nil {
				continue // Keep trying
			}
			if status.BackendState != lastState {
				logf("vpn: state %s -> %s", lastState, status.BackendState)
				lastState = status.BackendState
			}
			if status.BackendState == "Running" {
				return nil
			}
		}
	}
}

// Disconnect closes the network connection.
func (s *NetworkServer) Disconnect() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.backend == nil {
		return nil
	}

	err := s.backend.Close()
	s.backend = nil
	s.connected = false
	s.releaseStateLock()

	// Fix state file ownership after tsnet has finished writing.
	// tsnet rewrites tailscaled.state atomically (temp file + rename),
	// so new root-owned files may have been created since Connect().
	// This ensures the final on-disk state is accessible to the
	// non-root worker process. See issue #176. A worker-session client never
	// wrote there.
	if s.mode != ModeWorkerSession {
		FixStatePermissions()
	}

	return err
}

// IsConnected returns true if connected to the network.
func (s *NetworkServer) IsConnected() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.connected || s.backend == nil {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// Verify actual connection status
	status, err := s.backend.Status(ctx)
	if err != nil {
		return false
	}

	return status.BackendState == "Running"
}

// GetIPv4 returns the node's IPv4 address on the network.
func (s *NetworkServer) GetIPv4() (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return "", fmt.Errorf("not connected to network")
	}

	ip4, _ := s.backend.TailscaleIPs()
	if !ip4.IsValid() {
		return "", fmt.Errorf("no IPv4 address assigned")
	}

	return ip4.String(), nil
}

// GetIPv6 returns the node's IPv6 address on the network.
func (s *NetworkServer) GetIPv6() (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return "", fmt.Errorf("not connected to network")
	}

	_, ip6 := s.backend.TailscaleIPs()
	if !ip6.IsValid() {
		return "", fmt.Errorf("no IPv6 address assigned")
	}

	return ip6.String(), nil
}

// GetIPs returns all network IPs assigned to this node.
func (s *NetworkServer) GetIPs() ([]netip.Addr, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return nil, fmt.Errorf("not connected to network")
	}

	ip4, ip6 := s.backend.TailscaleIPs()
	var ips []netip.Addr
	if ip4.IsValid() {
		ips = append(ips, ip4)
	}
	if ip6.IsValid() {
		ips = append(ips, ip6)
	}
	return ips, nil
}

// GetIPsContext reads assigned addresses with a deadline in attached and TUN
// modes, where the address lookup may consult the local status API. The
// userspace backend already has the addresses in process.
func (s *NetworkServer) GetIPsContext(ctx context.Context) ([]netip.Addr, error) {
	s.mu.RLock()
	backend, mode := s.backend, s.mode
	s.mu.RUnlock()
	if backend == nil {
		return nil, fmt.Errorf("not connected to network")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var ip4, ip6 netip.Addr
	if mode == ModeUserspace {
		ip4, ip6 = backend.TailscaleIPs()
	} else {
		st, err := backend.Status(ctx)
		if err != nil {
			return nil, err
		}
		if st == nil || st.Self == nil {
			return nil, fmt.Errorf("mesh addresses unavailable")
		}
		ip4, ip6 = firstV4V6(st.Self.TailscaleIPs)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var ips []netip.Addr
	if ip4.IsValid() {
		ips = append(ips, ip4)
	}
	if ip6.IsValid() {
		ips = append(ips, ip6)
	}
	return ips, nil
}

// Hostname returns the configured hostname.
func (s *NetworkServer) Hostname() string {
	return s.hostname
}

// PeerIdentity is the verified mesh identity of a connecting peer, resolved via
// the tsnet/Tailscale control plane (WhoIs). It is the trust primitive behind
// mesh-native authorization for the terminal endpoint (citadel #585): a peer
// that can dial this node over the WireGuard mesh is already an authenticated
// member of the tailnet, and WhoIs turns its source address into the node and
// user the coordination server vouches for.
type PeerIdentity struct {
	// NodeName is the peer's MagicDNS/computed node name, for the audit log.
	// It is a DISPLAY value: it changes on rename, so it must never be used as a
	// trust key. Use StableID to bind to a specific device.
	NodeName string

	// LoginName is the tailnet user login the peer belongs to (e.g. an email).
	// Used both for the audit log and to derive a stable per-user terminal
	// session so a reconnecting peer re-attaches to its own shell. Like NodeName
	// it is display-oriented (a login can change); OwnerID is the stable owner
	// trust key.
	LoginName string

	// StableID is the coordination server's stable node identifier
	// (tailcfg.StableNodeID) for the peer. Unlike NodeName and the mesh IP it
	// SURVIVES a rename and is not reassigned when an IP is reused, so it is the
	// correct key for binding a delegation/transfer to a specific device
	// (aceteam#8553 S3.0). Empty when the coordination server did not vouch a
	// stable id; a caller binding on device identity MUST treat empty as
	// unverified and fail closed.
	StableID string

	// OwnerID is the stable numeric identifier (tailcfg.UserID in string form)
	// of the tailnet user that owns the peer. It is derived from the same field
	// the SameOwner check uses, so on a same-owner peer it equals this node's
	// owner. Unlike LoginName (a display login that can change) it is a stable
	// trust key. Empty when unknown; a caller binding on owner identity MUST
	// treat empty as unverified and fail closed.
	OwnerID string

	// SameOwner reports whether the peer belongs to the same tailnet user/org as
	// this node. This mirrors GetPeers' `peer.UserID == selfUserID` filter and is
	// cheap defense-in-depth: a shared-in node or a different tailnet user that
	// happens to be reachable is not treated as same-owner.
	SameOwner bool
}

// WhoIs resolves a remote address ("ip" or "ip:port", typically an inbound
// connection's RemoteAddr) to the verified mesh identity the coordination server
// vouches for. It returns an error when the address does not map to a known
// tailnet peer.
//
// Fail-safe contract (citadel #585): callers MUST treat any error as
// "unverified" and fall back to token auth — never authorize a session just
// because a connection looked like it arrived over the mesh.
func (s *NetworkServer) WhoIs(ctx context.Context, remoteAddr string) (*PeerIdentity, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return nil, fmt.Errorf("not connected to network")
	}

	who, err := s.backend.WhoIs(ctx, remoteAddr)
	if err != nil {
		return nil, fmt.Errorf("whois %s: %w", remoteAddr, err)
	}
	if who == nil || who.Node == nil {
		return nil, fmt.Errorf("whois %s: no node in response", remoteAddr)
	}

	id := &PeerIdentity{
		NodeName: who.Node.ComputedName,
		// StableID/OwnerID are the rename- and IP-reuse-stable trust keys
		// (aceteam#8553 S3.0). Both come straight from the WhoIs response the
		// coordination server vouched for; a display value (NodeName/LoginName)
		// is never substituted for them.
		StableID: string(who.Node.StableID),
	}
	// User is the owning tailnet user. UserID(0) is the zero value the string
	// form renders as "userid:0"; guard so an absent owner stays "" (empty ⇒
	// unverified) rather than a misleading concrete id.
	if !who.Node.User.IsZero() {
		id.OwnerID = who.Node.User.String()
	}
	if who.UserProfile != nil {
		id.LoginName = who.UserProfile.LoginName
	}

	// Same-owner check mirrors GetPeers: compare the peer's owning user against
	// self's, and require it is not a shared-in node (Sharer set). A best-effort
	// Status() failure leaves SameOwner false (fail-closed on the extra check).
	if status, serr := s.backend.Status(ctx); serr == nil && status.Self != nil {
		id.SameOwner = who.Node.User == status.Self.UserID && who.Node.Sharer == 0
	}

	return id, nil
}

// Listen creates a listener on the network for the given address.
// This allows exposing services to the AceTeam network.
func (s *NetworkServer) Listen(network, addr string) (net.Listener, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return nil, fmt.Errorf("not connected to network")
	}

	return s.backend.Listen(network, addr)
}

// ListenTLS creates a TLS listener with automatic certificate management.
func (s *NetworkServer) ListenTLS(network, addr string) (net.Listener, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return nil, fmt.Errorf("not connected to network")
	}

	return s.backend.ListenTLS(network, addr)
}

// Dial connects to a remote address on the network.
func (s *NetworkServer) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return nil, fmt.Errorf("not connected to network")
	}

	return s.backend.Dial(ctx, network, addr)
}

// Status returns the current network status.
func (s *NetworkServer) Status(ctx context.Context) (*NetworkStatus, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return &NetworkStatus{
			Connected: false,
		}, nil
	}

	status, err := s.backend.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get status: %w", err)
	}

	ip4, ip6 := s.backend.TailscaleIPs()
	var ipv4, ipv6 string
	if ip4.IsValid() {
		ipv4 = ip4.String()
	}
	if ip6.IsValid() {
		ipv6 = ip6.String()
	}

	// Use the actual registered hostname from Tailscale, not what we requested
	// Try DNSName first (contains the Headscale-assigned unique name)
	hostname := s.hostname
	if status.Self != nil {
		if status.Self.DNSName != "" {
			// DNSName is like "linux-node-fixture1.tailnet.ts.net." - extract first part
			dnsName := status.Self.DNSName
			if idx := strings.Index(dnsName, "."); idx > 0 {
				hostname = dnsName[:idx]
			}
		} else if status.Self.HostName != "" {
			hostname = status.Self.HostName
		}
	}

	// Extract Headscale numeric node ID from StableNodeID
	var nodeID string
	if status.Self != nil && !status.Self.ID.IsZero() {
		nodeID = string(status.Self.ID)
	}

	return &NetworkStatus{
		Connected:    status.BackendState == "Running",
		BackendState: status.BackendState,
		Hostname:     hostname,
		NodeID:       nodeID,
		IPv4:         ipv4,
		IPv6:         ipv6,
		ControlURL:   s.controlURL,
	}, nil
}

// BackendStatus returns the raw backend status (self node, peers, backend
// state) rather than the summarized NetworkStatus. Used where callers need
// fields the summary drops — e.g. the node key's expiry, in keyhealth.go.
func (s *NetworkServer) BackendStatus(ctx context.Context) (*ipnstate.Status, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return nil, fmt.Errorf("not connected to network")
	}
	return s.backend.Status(ctx)
}

// Redial asks the running backend to re-establish its control/map session
// without changing credentials. Used by the mesh session healer before any
// authkey fallback.
//
// The backend pointer is copied under the state lock, which is released before
// Start runs: a hung TUN Start must not stall Disconnect or every other status
// reader.
func (s *NetworkServer) Redial(ctx context.Context) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	if s.reauthPending() {
		return errMeshReauthPending
	}
	backend, err := s.currentBackend()
	if err != nil {
		return err
	}
	return backend.Redial(ctx)
}

// Reauth applies a fresh authkey to the running backend in place, preserving
// the machine key (and therefore the node's IP) and every open listener.
func (s *NetworkServer) Reauth(ctx context.Context, authKey string) error {
	s.startMu.Lock()
	defer s.startMu.Unlock()
	backend, err := s.currentBackend()
	if err != nil {
		return err
	}
	if err := backend.Reauth(ctx, authKey); err != nil {
		return err
	}
	s.noteReauthApplied()
	return nil
}

// TryRedial is Redial for the healer: it refuses instead of waiting when a
// Start is already in flight, and it returns when ctx is done even if the
// backend's Start ignores cancellation. The goroutine keeps startMu until
// Start really returns, so a later Try cannot start a concurrent one.
func (s *NetworkServer) TryRedial(ctx context.Context) (bool, error) {
	return s.tryStart(ctx, func() error {
		if s.reauthPending() {
			return errMeshReauthPending
		}
		return nil
	}, func(backend Backend) error { return backend.Redial(ctx) })
}

// TryReauth is Reauth for the healer; see TryRedial.
func (s *NetworkServer) TryReauth(ctx context.Context, authKey string) (bool, error) {
	return s.tryStart(ctx, nil, func(backend Backend) error {
		reauthErr := backend.Reauth(ctx, authKey)
		// Record the window before the goroutine releases startMu. A Redial
		// already waiting for the lock must not slip in between the backend
		// returning and the window being written: Start returns before the
		// authkey login has necessarily settled, and a Redial would restart
		// the control client and discard it. This also covers a login that
		// outlived the tick deadline and is still running in the background.
		if reauthErr == nil || errors.Is(reauthErr, context.Canceled) || errors.Is(reauthErr, context.DeadlineExceeded) {
			s.noteReauthApplied()
		}
		return reauthErr
	})
}

func (s *NetworkServer) tryStart(ctx context.Context, preflight func() error, start func(Backend) error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !s.startMu.TryLock() {
		return false, errMeshStartBusy
	}
	if preflight != nil {
		if err := preflight(); err != nil {
			s.startMu.Unlock()
			return false, err
		}
	}
	backend, err := s.currentBackend()
	if err != nil {
		s.startMu.Unlock()
		return false, err
	}
	done := make(chan error, 1)
	go func() {
		defer s.startMu.Unlock()
		done <- start(backend)
	}()
	select {
	case err := <-done:
		return true, err
	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// clock is the clock used for the reauth window.
func (s *NetworkServer) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// noteReauthApplied starts the window in which a Redial must not restart the
// control client: the authkey login has been submitted but may not have
// completed. Callers hold startMu, so a Redial cannot interleave.
func (s *NetworkServer) noteReauthApplied() {
	s.reauthMu.Lock()
	s.reauthPendingUntil = s.clock().Add(meshHealReauthGrace)
	s.reauthMu.Unlock()
}

// reauthPending reports whether a Redial right now would clobber a login that
// may still be in flight.
func (s *NetworkServer) reauthPending() bool {
	s.reauthMu.Lock()
	defer s.reauthMu.Unlock()
	if s.reauthPendingUntil.IsZero() {
		return false
	}
	if s.clock().Before(s.reauthPendingUntil) {
		return true
	}
	s.reauthPendingUntil = time.Time{}
	return false
}

// currentBackend returns the live backend without holding the state lock
// across a backend call.
func (s *NetworkServer) currentBackend() (Backend, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.backend == nil {
		return nil, fmt.Errorf("not connected to network")
	}
	return s.backend, nil
}

// KeepAlive triggers Tailscale control plane activity to keep Headscale's lastSeen fresh.
// Should be called periodically (every 60s). Safe to call when not connected.
func (s *NetworkServer) KeepAlive(ctx context.Context) error {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return nil // Not connected, nothing to do
	}

	_, err := s.backend.Status(ctx)
	if err != nil {
		return fmt.Errorf("failed to refresh status: %w", err)
	}

	return nil
}

// NetworkStatus represents the current network connection status.
type NetworkStatus struct {
	Connected    bool   `json:"connected"`
	BackendState string `json:"backend_state"`
	Hostname     string `json:"hostname"`
	NodeID       string `json:"node_id,omitempty"` // Headscale numeric node ID (StableNodeID)
	IPv4         string `json:"ipv4,omitempty"`
	IPv6         string `json:"ipv6,omitempty"`
	ControlURL   string `json:"control_url"`
}

// PeerInfo represents information about a peer node on the network.
type PeerInfo struct {
	Hostname string `json:"hostname"`
	DNSName  string `json:"dns_name,omitempty"`
	IP       string `json:"ip,omitempty"`
	Online   bool   `json:"online"`
	OS       string `json:"os,omitempty"`
	LastSeen string `json:"last_seen,omitempty"`
	// ExitNode is true when this process currently routes through the peer
	// as its exit node. ExitNodeOption is true when the peer offers to be an
	// exit node and the coordination server approved that route, so it could
	// be selected. Both come from the mesh library's status; citadel does not
	// select or advertise exit nodes itself yet.
	ExitNode       bool    `json:"exit_node,omitempty"`
	ExitNodeOption bool    `json:"exit_node_option,omitempty"`
	ShareeFor      string  `json:"sharee_for,omitempty"` // If shared by another user
	LatencyMs      float64 `json:"latency_ms,omitempty"` // Ping latency in milliseconds
	Connection     string  `json:"connection,omitempty"` // "direct" or "relay"
	Relay          string  `json:"relay,omitempty"`      // DERP region code if relay
	// Protocol is the WireGuard session protocol of this process's current
	// session with the peer: "wg-v1" or "wg-v1-ts-pqh-v1" (hybrid
	// post-quantum handshake). Empty when no session exists yet or the
	// library does not report one. It describes the session of the process
	// that built this value; another process negotiates its own sessions.
	Protocol string `json:"protocol,omitempty"`
}

// peerInfoFromStatus maps one tsnet peer to PeerInfo. The same-owner filter is
// the caller's job; this only translates fields.
func peerInfoFromStatus(peer *ipnstate.PeerStatus) PeerInfo {
	info := PeerInfo{
		Hostname:       peer.HostName,
		DNSName:        peer.DNSName,
		Online:         peer.Online,
		OS:             peer.OS,
		ExitNode:       peer.ExitNode,
		ExitNodeOption: peer.ExitNodeOption,
		Protocol:       peer.Protocol,
	}

	// Get the first IPv4 address if available
	for _, ip := range peer.TailscaleIPs {
		if ip.Is4() {
			info.IP = ip.String()
			break
		}
	}

	// Format last seen time
	if !peer.LastSeen.IsZero() {
		info.LastSeen = peer.LastSeen.Format("2006-01-02 15:04:05")
	}

	// Check if shared by another user
	if peer.ShareeNode {
		info.ShareeFor = "shared"
	}
	return info
}

// GetPeers returns a list of peer nodes on the network.
// Only returns peers belonging to the same user/organization.
func (s *NetworkServer) GetPeers(ctx context.Context) ([]PeerInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return nil, fmt.Errorf("not connected to network")
	}

	status, err := s.backend.Status(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get status: %w", err)
	}

	// Get current user's ID to filter peers to same org
	var selfUserID tailcfg.UserID
	if status.Self != nil {
		selfUserID = status.Self.UserID
	}

	peers := make([]PeerInfo, 0, len(status.Peer))
	for _, peer := range status.Peer {
		if peer == nil {
			continue
		}

		// Filter: only show peers from the same user/org
		// If selfUserID is 0 (unknown), show all peers as fallback
		if selfUserID != 0 && peer.UserID != selfUserID {
			continue
		}

		info := peerInfoFromStatus(peer)

		peers = append(peers, info)
	}

	return peers, nil
}

// PingPeer pings a peer and returns latency and connection info.
func (s *NetworkServer) PingPeer(ctx context.Context, ip string) (latencyMs float64, connType string, relay string, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.backend == nil {
		return 0, "", "", fmt.Errorf("not connected")
	}

	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return 0, "", "", err
	}

	result, err := s.backend.Ping(ctx, addr, tailcfg.PingDisco)
	if err != nil {
		return 0, "", "", err
	}

	latencyMs = result.LatencySeconds * 1000
	if result.DERPRegionCode != "" {
		connType = "relay"
		relay = result.DERPRegionCode
	} else if result.Endpoint != "" {
		connType = "direct"
	}

	return latencyMs, connType, relay, nil
}
