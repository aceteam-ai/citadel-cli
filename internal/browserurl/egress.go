package browserurl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// EgressGuard is a loopback HTTP proxy that every connection of a guarded
// co-browse browser goes through (--proxy-server, with loopback not bypassed).
// Local mode always uses one; a node-wide session uses one when the node is set
// to public-only browsing (citadel-cli#1867). It resolves each destination
// itself, refuses any address BlockedAddr rejects or that is this machine's
// own or on one of its directly attached networks (ownNet), and connects to
// the exact address it checked. So the address policy holds
// where the browser actually connects: for redirects, scripts, iframes and
// subresources, and across DNS rebinding, not only for the URL an agent asked
// to open. Plain HTTP is forwarded; HTTPS and WebSockets use CONNECT.
//
// Known gap: a destination that is the home router's own public IPv4 address
// can be answered by hairpin NAT with a port-forwarded service on the home
// network. The guard cannot tell that address from any other public one.
type EgressGuard struct {
	resolve           Resolver
	dial              func(ctx context.Context, network, addr string) (net.Conn, error)
	onRefused         func(scheme, host string)
	allowAllAddresses bool
	own               *ownNet
	ln                net.Listener
	srv               *http.Server
	fwd               *http.Transport

	refused    atomic.Int64
	mu         sync.Mutex
	conns      map[net.Conn]struct{}
	httpCancel map[uint64]context.CancelFunc
	nextHTTP   atomic.Uint64
	// trafficMu waits for requests admitted before a mid-session hold to finish.
	trafficMu sync.RWMutex

	// slots bounds the requests and tunnels served at once; idle ends a tunnel
	// that has moved no bytes in either direction for that long.
	slots chan struct{}
	idle  time.Duration

	// canaryHost is a random name the guard answers itself (VerifyRouted).
	canaryHost     string
	canarySeen     atomic.Bool
	trafficAllowed atomic.Bool
	// closing is set by Close; failed is closed when Serve exits without it.
	closing atomic.Bool
	failed  chan struct{}
}

// ErrEgressRefused is returned when a destination is not a public address.
var ErrEgressRefused = errors.New("destination refused by the co-browse egress guard")

// EgressGuardOptions configures StartEgressGuardWithOptions. Zero values take
// the system resolver and dialer and report nothing.
type EgressGuardOptions struct {
	Resolve Resolver
	Dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	// Listener accepts proxy connections. A workspace can supply an owner-only
	// Unix listener so its networkless container has no host TCP route. The
	// caller owns the socket path and must remove it after Close.
	Listener net.Listener
	// OnRefused, when set, is called once per refused request with the scheme
	// ("http" for a forwarded request, "https" for a CONNECT tunnel) and the
	// lower-cased host, without port, path or query. It runs on the request's
	// goroutine and must not block.
	OnRefused func(scheme, host string)
	// Interfaces lists this machine's interface addresses and on-link
	// prefixes. Nil reads the machine's own (DefaultInterfacePrefixes).
	Interfaces InterfacePrefixes
	// HoldTraffic admits only the route-check canary until AllowTraffic. This
	// lets an effect watcher arm before a page can send a real request.
	HoldTraffic bool
	// AllowAllAddresses makes this a routing and crash kill-switch proxy only.
	// The default public-only policy remains in force when this is false.
	// Use only for a browser effect guard, armed or in standby, on a node
	// without public-only policy.
	AllowAllAddresses bool
	// MaxConns bounds the forwarded requests and CONNECT tunnels open at once;
	// one more is refused with 503. Zero takes DefaultEgressMaxConns.
	MaxConns int
	// IdleTimeout closes a tunnel or a kept-alive proxy connection that has
	// carried nothing for that long. Zero takes DefaultEgressIdleTimeout.
	IdleTimeout time.Duration
}

// Defaults for EgressGuardOptions. A browser opens at most a few dozen
// connections to one proxy, so the cap only stops a runaway local client.
const (
	DefaultEgressMaxConns    = 256
	DefaultEgressIdleTimeout = 5 * time.Minute
)

// ErrEgressBusy is returned when the guard is at its connection cap.
var ErrEgressBusy = errors.New("co-browse egress guard is at its connection limit")

// StartEgressGuard listens on 127.0.0.1. resolve and dial default to the
// system resolver and dialer.
func StartEgressGuard(resolve Resolver, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (*EgressGuard, error) {
	return StartEgressGuardWithOptions(EgressGuardOptions{Resolve: resolve, Dial: dial})
}

// StartEgressGuardWithOptions is StartEgressGuard with a refusal callback.
func StartEgressGuardWithOptions(o EgressGuardOptions) (*EgressGuard, error) {
	resolve, dial := o.Resolve, o.Dial
	if resolve == nil {
		resolve = DefaultResolver
	}
	if dial == nil {
		d := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
		dial = d.DialContext
	}
	ln := o.Listener
	if ln == nil {
		var err error
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("start co-browse egress guard: %w", err)
		}
	} else if _, ok := ln.(*net.UnixListener); !ok {
		return nil, fmt.Errorf("start co-browse egress guard: supplied listener must be a Unix socket")
	}
	var tok [12]byte
	if _, err := rand.Read(tok[:]); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("start co-browse egress guard: %w", err)
	}
	g := &EgressGuard{
		resolve: resolve, dial: dial, onRefused: o.OnRefused, own: newOwnNet(o.Interfaces), allowAllAddresses: o.AllowAllAddresses,
		ln: ln, conns: map[net.Conn]struct{}{}, httpCancel: map[uint64]context.CancelFunc{},
		canaryHost: hex.EncodeToString(tok[:]) + canarySuffix,
		failed:     make(chan struct{}),
	}
	g.trafficAllowed.Store(!o.HoldTraffic)
	maxConns, idle := o.MaxConns, o.IdleTimeout
	if maxConns <= 0 {
		maxConns = DefaultEgressMaxConns
	}
	if idle <= 0 {
		idle = DefaultEgressIdleTimeout
	}
	g.slots, g.idle = make(chan struct{}, maxConns), idle
	g.fwd = &http.Transport{
		Proxy:                 nil,
		DialContext:           g.guardedDial,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	}
	g.srv = &http.Server{Handler: g, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: idle}
	go func() {
		_ = g.srv.Serve(ln)
		if !g.closing.Load() {
			close(g.failed)
		}
	}()
	return g, nil
}

// canarySuffix is under the reserved .invalid TLD, so a canary request that
// bypassed the guard could never resolve anywhere.
const canarySuffix = ".egress-canary.invalid"

// CanaryURL is a URL only this guard answers. A browser that loads it has
// sent at least that request through the guard.
func (g *EgressGuard) CanaryURL() string { return "http://" + g.canaryHost + "/" }

// CanarySeen reports whether a request for CanaryURL's host reached the guard.
func (g *EgressGuard) CanarySeen() bool { return g.canarySeen.Load() }

// AllowTraffic opens the proxy after the browser interceptor is armed.
func (g *EgressGuard) AllowTraffic() { g.trafficAllowed.Store(true) }

// HoldTraffic closes established tunnels and waits for all previously admitted
// requests to finish. The caller can then attach browser interception before
// reopening the proxy. A failed attachment must close the proxy.
func (g *EgressGuard) HoldTraffic() {
	g.mu.Lock()
	g.trafficAllowed.Store(false)
	for _, cancel := range g.httpCancel {
		cancel()
	}
	for c := range g.conns {
		_ = c.Close()
	}
	g.mu.Unlock()
	g.trafficMu.Lock()
	g.trafficMu.Unlock()
	g.fwd.CloseIdleConnections()
}

// Failed is closed when the guard stops serving without Close being called.
// A browser behind a dead guard has no route, but its session should end.
func (g *EgressGuard) Failed() <-chan struct{} { return g.failed }

// isCanary answers a canary request itself, never dialing anything.
func (g *EgressGuard) isCanary(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if strings.TrimSuffix(strings.ToLower(host), ".") != g.canaryHost {
		return false
	}
	g.canarySeen.Store(true)
	return true
}

// ProxyURL is the value for LaunchOptions.ProxyServer.
func (g *EgressGuard) ProxyURL() string { return "http://" + g.ln.Addr().String() }

// Refused reports how many connections were refused.
func (g *EgressGuard) Refused() int64 { return g.refused.Load() }

// Close stops the guard and drops open tunnels.
func (g *EgressGuard) Close() {
	g.closing.Store(true)
	g.mu.Lock()
	for _, cancel := range g.httpCancel {
		cancel()
	}
	g.mu.Unlock()
	_ = g.srv.Close()
	g.fwd.CloseIdleConnections()
	g.mu.Lock()
	for c := range g.conns {
		_ = c.Close()
	}
	g.mu.Unlock()
}

// checkedAddrs resolves host and returns its addresses, refusing if any is not
// public (an attacker-controlled name that mixes public and private answers is
// refused outright).
func (g *EgressGuard) checkedAddrs(ctx context.Context, host string) ([]netip.Addr, error) {
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "" || (!g.allowAllAddresses && (host == "localhost" || strings.HasSuffix(host, ".localhost"))) {
		return nil, ErrEgressRefused
	}
	if a, ok := ParseBrowserHost(host); ok {
		if !g.allowAllAddresses && (BlockedAddr(a) || g.own.contains(a)) {
			return nil, ErrEgressRefused
		}
		return []netip.Addr{a}, nil
	}
	if LooksNumericHost(host) {
		return nil, ErrEgressRefused
	}
	addrs, err := g.resolve(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, fmt.Errorf("resolve %s: %v", host, err)
	}
	for _, a := range addrs {
		if !g.allowAllAddresses && (BlockedAddr(a) || g.own.contains(a)) {
			return nil, ErrEgressRefused
		}
	}
	return addrs, nil
}

// guardedDial resolves, checks, and dials a checked address (never the name).
func (g *EgressGuard) guardedDial(ctx context.Context, network, hostport string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return nil, err
	}
	if p, err := strconv.Atoi(port); err != nil || p <= 0 || p > 65535 {
		return nil, ErrEgressRefused
	}
	addrs, err := g.checkedAddrs(ctx, host)
	if err != nil {
		if errors.Is(err, ErrEgressRefused) {
			g.refused.Add(1)
		}
		return nil, err
	}
	// A permissive effect proxy must not tunnel back into itself. Besides
	// recursion, that could turn a browser request into an unbounded proxy loop.
	if g.allowAllAddresses && port == strconv.Itoa(g.ln.Addr().(*net.TCPAddr).Port) {
		for _, a := range addrs {
			if a.IsLoopback() || a.IsUnspecified() {
				return nil, ErrEgressRefused
			}
		}
	}
	var lastErr error
	for _, a := range addrs {
		c, err := g.dial(ctx, network, net.JoinHostPort(a.Unmap().String(), port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (g *EgressGuard) track(c net.Conn, on bool) {
	g.mu.Lock()
	if on {
		g.conns[c] = struct{}{}
	} else {
		delete(g.conns, c)
	}
	g.mu.Unlock()
}

func refuseResponse(w http.ResponseWriter, err error) {
	code := http.StatusBadGateway
	if errors.Is(err, ErrEgressRefused) {
		code = http.StatusForbidden
	}
	http.Error(w, "Citadel co-browse: "+http.StatusText(code), code)
}

// reportRefused passes a refusal to OnRefused with the host reduced to a
// bounded, lower-cased name or address: never a port, path or query.
func (g *EgressGuard) reportRefused(err error, scheme, host string) {
	if g.onRefused == nil || !errors.Is(err, ErrEgressRefused) {
		return
	}
	g.onRefused(scheme, logHost(host))
}

// logHost keeps only characters a host name or address literal can hold, so
// a request cannot write arbitrary text into a log line.
func logHost(host string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(host) {
		if b.Len() >= 253 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == ':', r == '[', r == ']', r == '_':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

// acquire takes a connection slot without waiting; release returns it.
func (g *EgressGuard) acquire() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g *EgressGuard) release() { <-g.slots }

// ServeHTTP handles CONNECT tunnels and absolute-URI HTTP requests.
func (g *EgressGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Taken before the slot so that HoldTraffic returns only after every
	// drained request has also given its slot back.
	g.trafficMu.RLock()
	defer g.trafficMu.RUnlock()
	if !g.acquire() {
		http.Error(w, "Citadel co-browse: "+ErrEgressBusy.Error(), http.StatusServiceUnavailable)
		return
	}
	defer g.release()
	if r.Method == http.MethodConnect {
		g.serveConnect(w, r)
		return
	}
	if r.URL == nil || !r.URL.IsAbs() || r.URL.Scheme != "http" {
		http.Error(w, "proxy requests only", http.StatusBadRequest)
		return
	}
	if g.isCanary(r.URL.Host) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !g.trafficAllowed.Load() {
		http.Error(w, "Citadel co-browse: guard not armed", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	key := g.nextHTTP.Add(1)
	g.mu.Lock()
	if !g.trafficAllowed.Load() {
		g.mu.Unlock()
		cancel()
		http.Error(w, "Citadel co-browse: guard not armed", http.StatusForbidden)
		return
	}
	g.httpCancel[key] = cancel
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		delete(g.httpCancel, key)
		g.mu.Unlock()
		cancel()
	}()
	out := r.Clone(ctx)
	out.RequestURI = ""
	for _, h := range []string{"Proxy-Connection", "Proxy-Authorization", "Connection", "Keep-Alive", "Te", "Trailer", "Upgrade"} {
		out.Header.Del(h)
	}
	resp, err := g.fwd.RoundTrip(out)
	if err != nil {
		g.reportRefused(err, "http", r.URL.Hostname())
		refuseResponse(w, err)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (g *EgressGuard) serveConnect(w http.ResponseWriter, r *http.Request) {
	if g.isCanary(r.Host) {
		// A browser may upgrade the canary to HTTPS; seeing the CONNECT is
		// enough, and nothing is tunneled.
		http.Error(w, "Citadel co-browse: canary", http.StatusForbidden)
		return
	}
	if !g.trafficAllowed.Load() {
		http.Error(w, "Citadel co-browse: guard not armed", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	upstream, err := g.guardedDial(ctx, "tcp", r.Host)
	cancel()
	if err != nil {
		host := r.Host
		if h, _, serr := net.SplitHostPort(r.Host); serr == nil {
			host = h
		}
		g.reportRefused(err, "https", host)
		refuseResponse(w, err)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "tunnel unsupported", http.StatusInternalServerError)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	g.mu.Lock()
	if !g.trafficAllowed.Load() {
		g.mu.Unlock()
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	g.conns[client] = struct{}{}
	g.conns[upstream] = struct{}{}
	g.mu.Unlock()
	_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	// Either direction moving bytes keeps the whole tunnel alive.
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	done := make(chan struct{}, 2)
	go func() {
		if buf != nil && buf.Reader.Buffered() > 0 {
			_, _ = io.CopyN(upstream, buf, int64(buf.Reader.Buffered()))
		}
		_, _ = io.Copy(upstream, idleReader{client, &last, g.idle})
		done <- struct{}{}
	}()
	go func() { _, _ = io.Copy(client, idleReader{upstream, &last, g.idle}); done <- struct{}{} }()
	<-done
	_ = client.Close()
	_ = upstream.Close()
	<-done
	g.track(client, false)
	g.track(upstream, false)
}

// idleReader reads from c with a deadline that bytes moving in either
// direction of the tunnel push forward. A read that times out while the other
// side moved recently is retried; one that times out after idle of silence
// ends the copy, which closes the tunnel.
type idleReader struct {
	c    net.Conn
	last *atomic.Int64
	idle time.Duration
}

func (r idleReader) Read(p []byte) (int, error) {
	for {
		_ = r.c.SetReadDeadline(time.Unix(0, r.last.Load()).Add(r.idle))
		n, err := r.c.Read(p)
		if n > 0 {
			r.last.Store(time.Now().UnixNano())
		}
		var ne net.Error
		if n == 0 && errors.As(err, &ne) && ne.Timeout() &&
			time.Since(time.Unix(0, r.last.Load())) < r.idle {
			continue
		}
		return n, err
	}
}
