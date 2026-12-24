// internal/network/session_mesh.go
// Attaching a short-lived client command to a running worker's mesh session
// over the worker's local control endpoint (citadel-cli#2351).
//
// A second tsnet instance started in the worker's state directory rewrites
// tailscaled.state and competes with the worker for the node's identity; the
// worker's gateway then stops answering other nodes. Commands that only need
// to dial peers and read the peer list (proxy, socks, connect) therefore ask
// the worker to do it for them, through the same owner-only socket (or
// admin-only named pipe) the session verbs already use. Nothing in the state
// directory is written by the attaching process.
package network

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/worklock"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
)

// ModeWorkerSession rides the mesh of a running `citadel work` (or presence)
// session through its local control endpoint. Unlike ModeAttached there is no
// kernel route: every dial is carried by the worker's own tsnet.
const ModeWorkerSession BackendMode = "worker-session"

const (
	sessionMeshStatusRoute = "/citadel/session/v1/mesh/status"
	sessionMeshDialRoute   = "/citadel/session/v1/mesh/dial"

	// sessionMeshDialTimeout bounds the worker-side mesh dial when the
	// client's request carries no deadline of its own.
	sessionMeshDialTimeout = 30 * time.Second
)

// ErrWorkerSessionUnsupported is returned for operations a worker-session
// client cannot perform: it holds no mesh identity, so it cannot listen,
// re-authorize, or answer WhoIs on the node's behalf.
var ErrWorkerSessionUnsupported = errors.New("not available while attached to the running worker's mesh session")

var preferWorkerSession atomic.Bool

// PreferWorkerSessionAttach makes this process attach to a running worker's
// mesh session instead of starting its own tsnet in the worker's state
// directory. It is for short-lived client commands that only dial peers and
// read the peer list. With it set, a process that finds the worker lock held
// but no worker session endpoint refuses to start rather than rewriting the
// worker's state files.
func PreferWorkerSessionAttach() { preferWorkerSession.Store(true) }

// workerLockHeld is a seam for tests; production asks the worker lock itself.
var workerLockHeld = worklock.IsHeld

// selectClientBackend extends SelectBackend for a process that opted into
// PreferWorkerSessionAttach.
func selectClientBackend(stateDir string, attach bool) (BackendMode, error) {
	kind, err := probeLocalControlEndpoint(stateDir)
	if err != nil {
		return "", err
	}
	switch kind {
	case "tun":
		return ModeAttached, nil
	case "unknown":
		return "", fmt.Errorf("unrecognized live local control endpoint; refusing to start a second mesh backend")
	case "session":
		if attach {
			return ModeWorkerSession, nil
		}
	}
	if attach {
		if held, pid := workerLockHeld(stateDir); held {
			return "", fmt.Errorf("a citadel worker (pid %d) holds this node's network identity, but its local control endpoint is not reachable from this process; "+
				"refusing to start a second connection that would rewrite the worker's network state (run this command as the worker's user, or stop the worker first)", pid)
		}
	}
	return ModeUserspace, nil
}

// SessionMeshSource is what the worker side needs to serve attached clients.
// *NetworkServer satisfies it.
type SessionMeshSource interface {
	BackendStatus(ctx context.Context) (*ipnstate.Status, error)
	Dial(ctx context.Context, network, addr string) (net.Conn, error)
}

// RegisterSessionMeshRoutes adds the mesh status and dial verbs to a session
// control mux. The mux must only be served on the owner-only local control
// endpoint (ListenSessionControl); it is the same authority boundary as the
// session stop verb.
func RegisterSessionMeshRoutes(mux *http.ServeMux, src SessionMeshSource) {
	mux.HandleFunc("GET "+sessionMeshStatusRoute, func(w http.ResponseWriter, r *http.Request) {
		st, err := src.BackendStatus(r.Context())
		if err != nil || st == nil {
			http.Error(w, "mesh status unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(st)
	})
	mux.HandleFunc("POST "+sessionMeshDialRoute, func(w http.ResponseWriter, r *http.Request) {
		addr := r.URL.Query().Get("addr")
		if err := validateSessionDialAddr(addr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "dial not supported on this transport", http.StatusInternalServerError)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), sessionMeshDialTimeout)
		upstream, err := src.Dial(ctx, "tcp", addr)
		cancel()
		if err != nil {
			http.Error(w, "mesh dial failed", http.StatusBadGateway)
			return
		}
		client, buf, err := hj.Hijack()
		if err != nil {
			upstream.Close()
			return
		}
		if _, err := client.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")); err != nil {
			client.Close()
			upstream.Close()
			return
		}
		// Bytes the client sent after its request line are already buffered.
		var fromClient io.Reader = client
		if n := buf.Reader.Buffered(); n > 0 {
			pending, _ := buf.Reader.Peek(n)
			fromClient = io.MultiReader(bytes.NewReader(append([]byte(nil), pending...)), client)
		}
		splice(client, fromClient, upstream)
	})
}

// validateSessionDialAddr accepts only an ip:port on the mesh ranges. The
// worker dials nothing else on a client's behalf: not a hostname (no DNS on
// the worker's account) and not a LAN or loopback address.
func validateSessionDialAddr(addr string) error {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return fmt.Errorf("dial address must be a mesh ip:port")
	}
	if ap.Port() == 0 || !isMeshAddr(ap.Addr()) {
		return fmt.Errorf("dial address must be a mesh ip:port")
	}
	return nil
}

var (
	meshPrefix4 = netip.MustParsePrefix("100.64.0.0/10")
	meshPrefix6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

func isMeshAddr(a netip.Addr) bool {
	a = a.Unmap()
	return meshPrefix4.Contains(a) || meshPrefix6.Contains(a)
}

// splice copies both directions and closes both ends when either finishes.
func splice(client net.Conn, fromClient io.Reader, upstream net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, fromClient); done <- struct{}{} }()
	go func() { _, _ = io.Copy(client, upstream); done <- struct{}{} }()
	<-done
	client.Close()
	upstream.Close()
	<-done
}

// workerSessionBackend is the client side: status and dials go to the worker.
type workerSessionBackend struct {
	stateDir string
}

func newWorkerSessionBackend(stateDir string) *workerSessionBackend {
	return &workerSessionBackend{stateDir: stateDir}
}

func (b *workerSessionBackend) Up(ctx context.Context) error {
	if _, err := b.Status(ctx); err != nil {
		return fmt.Errorf("attach to running citadel worker: %w", err)
	}
	return nil
}

// Close detaches; the worker's mesh is not this process's to stop.
func (b *workerSessionBackend) Close() error { return nil }

func (b *workerSessionBackend) Status(ctx context.Context) (*ipnstate.Status, error) {
	resp, err := SessionControlRequest(ctx, b.stateDir, http.MethodGet, sessionMeshStatusRoute)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusNotFound {
			return nil, errors.New("the running worker does not offer mesh attach (update it to this version)")
		}
		return nil, fmt.Errorf("worker mesh status: HTTP %d", resp.StatusCode)
	}
	var st ipnstate.Status
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&st); err != nil {
		return nil, fmt.Errorf("decode worker mesh status: %w", err)
	}
	return &st, nil
}

func (b *workerSessionBackend) TailscaleIPs() (netip.Addr, netip.Addr) {
	ctx, cancel := context.WithTimeout(context.Background(), meshIPsTimeout)
	defer cancel()
	st, err := b.Status(ctx)
	if err != nil || st == nil || st.Self == nil {
		return netip.Addr{}, netip.Addr{}
	}
	return firstV4V6(st.Self.TailscaleIPs)
}

func (b *workerSessionBackend) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, fmt.Errorf("%s: only tcp is supported", ErrWorkerSessionUnsupported)
	}
	addr, err := b.resolveDialAddr(ctx, addr)
	if err != nil {
		return nil, err
	}
	conn, err := dialLocalControlRaw(ctx, LocalAPISocketPath(b.stateDir))
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	req := "POST " + sessionMeshDialRoute + "?addr=" + url.QueryEscape(addr) +
		" HTTP/1.1\r\nHost: citadel.local\r\nContent-Length: 0\r\n\r\n"
	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("worker mesh dial: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		conn.Close()
		return nil, fmt.Errorf("worker mesh dial %s: HTTP %d", addr, resp.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})
	return &bufferedConn{Conn: conn, r: br}, nil
}

// resolveDialAddr turns a peer name into its mesh IP from the worker's peer
// list, so the worker itself only ever dials a mesh ip:port.
func (b *workerSessionBackend) resolveDialAddr(ctx context.Context, addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", err
	}
	if _, err := netip.ParseAddr(host); err != nil {
		st, serr := b.Status(ctx)
		if serr != nil {
			return "", serr
		}
		ip, ok := peerIPByName(st, host)
		if !ok {
			return "", fmt.Errorf("no mesh peer named %q", host)
		}
		addr = net.JoinHostPort(ip.String(), port)
	}
	if err := validateSessionDialAddr(addr); err != nil {
		return "", err
	}
	return addr, nil
}

// peerIPByName matches a peer by host name, MagicDNS name, or the first
// label of its MagicDNS name, case-insensitively.
func peerIPByName(st *ipnstate.Status, name string) (netip.Addr, bool) {
	if st == nil {
		return netip.Addr{}, false
	}
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	for _, p := range st.Peer {
		if p == nil {
			continue
		}
		dns := strings.TrimSuffix(strings.ToLower(p.DNSName), ".")
		label, _, _ := strings.Cut(dns, ".")
		if name != strings.ToLower(p.HostName) && name != dns && name != label {
			continue
		}
		v4, v6 := firstV4V6(p.TailscaleIPs)
		if v4.IsValid() {
			return v4, true
		}
		if v6.IsValid() {
			return v6, true
		}
	}
	return netip.Addr{}, false
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

func (b *workerSessionBackend) Listen(string, string) (net.Listener, error) {
	return nil, ErrWorkerSessionUnsupported
}

func (b *workerSessionBackend) ListenTLS(string, string) (net.Listener, error) {
	return nil, ErrWorkerSessionUnsupported
}

func (b *workerSessionBackend) Ping(context.Context, netip.Addr, tailcfg.PingType) (*ipnstate.PingResult, error) {
	return nil, ErrWorkerSessionUnsupported
}

func (b *workerSessionBackend) WhoIs(context.Context, string) (*apitype.WhoIsResponse, error) {
	return nil, ErrWorkerSessionUnsupported
}

func (b *workerSessionBackend) Redial(context.Context) error { return ErrWorkerSessionUnsupported }

func (b *workerSessionBackend) Reauth(context.Context, string) error {
	return ErrWorkerSessionUnsupported
}
