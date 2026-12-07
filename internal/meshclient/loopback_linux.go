//go:build linux

package meshclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"syscall"
	"time"
)

// ErrNotLoopback is returned when the requested bind is anything but 127.0.0.1.
var ErrNotLoopback = errors.New("mesh chat HTTP endpoint must bind 127.0.0.1")

// admitTCPListener closes every connection whose owning uid is not allowed
// before the HTTP layer reads a byte from it. The uid is the one the kernel
// records for the client's own socket, found by the connection's address pair; a
// header or any client-supplied value is never consulted.
type admitTCPListener struct {
	*net.TCPListener
	allowed []uint32
	table   SocketTable
	refused atomic.Int64
	logf    func(string, ...any)
}

func (l *admitTCPListener) Accept() (net.Conn, error) {
	for {
		c, err := l.TCPListener.AcceptTCP()
		if err != nil {
			return nil, err
		}
		if l.admit(c) {
			return c, nil
		}
		_ = c.Close()
		if n := l.refused.Add(1); n == 1 || n%100 == 0 {
			l.logf("mesh chat HTTP endpoint: refused %d connection(s) from users not on the allowlist", n)
		}
	}
}

func (l *admitTCPListener) admit(c *net.TCPConn) bool {
	local, lok := c.LocalAddr().(*net.TCPAddr)
	remote, rok := c.RemoteAddr().(*net.TCPAddr)
	if !lok || !rok {
		return false
	}
	la, lok := netip.AddrFromSlice(local.IP)
	ra, rok := netip.AddrFromSlice(remote.IP)
	if !lok || !rok {
		return false
	}
	return l.admitAddrs(netip.AddrPortFrom(la, uint16(local.Port)), netip.AddrPortFrom(ra, uint16(remote.Port)))
}

// admitAddrs is the whole decision for an accepted connection's address pair: the
// client must be on loopback, exactly one established table row must be its own
// socket, and that row's owner must be on the lane's list.
func (l *admitTCPListener) admitAddrs(local, remote netip.AddrPort) bool {
	if !remote.Addr().Unmap().IsLoopback() {
		return false
	}
	uid, err := PeerUID(l.table, local, remote)
	return err == nil && Admit(uid, l.allowed)
}

func holdersOf(table SocketTable, port int) []uint32 {
	rows, err := LoopbackListeners(table, uint16(port))
	if err != nil {
		return nil
	}
	seen := map[uint32]bool{}
	var uids []uint32
	for _, r := range rows {
		if !seen[r.UID] {
			seen[r.UID] = true
			uids = append(uids, r.UID)
		}
	}
	return uids
}

// ServeLoopback serves cfg.Handler on 127.0.0.1 until ctx ends, admitting only
// connections owned by a uid in cfg.AllowedUIDs.
func ServeLoopback(ctx context.Context, cfg LoopbackConfig) error {
	if len(cfg.AllowedUIDs) == 0 {
		return errors.New("mesh chat HTTP endpoint: empty allowlist, not serving")
	}
	if cfg.Handler == nil {
		return errors.New("mesh chat HTTP endpoint: handler required")
	}
	ap, err := netip.ParseAddrPort(cfg.Addr)
	if err != nil || ap.Addr() != netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
		return fmt.Errorf("%w (got %q)", ErrNotLoopback, cfg.Addr)
	}
	logf := cfg.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	table := cfg.Table
	if table == nil {
		table = ProcSocketTable{}
	}
	ln, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(ap))
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return &PortHeldError{Port: int(ap.Port()), UIDs: holdersOf(table, int(ap.Port()))}
		}
		return fmt.Errorf("mesh chat HTTP endpoint: listen: %w", err)
	}
	defer ln.Close()
	if a, ok := ln.Addr().(*net.TCPAddr); !ok || !a.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		return ErrNotLoopback
	}
	// Also take [::1] on the same port, so another user cannot bind the IPv6
	// loopback port while this lane is up (a client resolving "localhost" to ::1
	// would reach them). Best effort: a host without IPv6 loopback is fine; a port
	// already held on ::1 is logged with its owner and the lane still serves IPv4.
	port := ln.Addr().(*net.TCPAddr).Port
	ln6, err6 := net.ListenTCP("tcp6", &net.TCPAddr{IP: net.IPv6loopback, Port: port})
	switch {
	case err6 == nil:
		defer ln6.Close()
	case errors.Is(err6, syscall.EADDRINUSE):
		ln6 = nil
		logf("%s", (&PortHeldError{Port: port, UIDs: holdersOf(table, port)}).RefusalLine(true))
	default:
		ln6 = nil
		logf("mesh chat HTTP endpoint: not listening on the IPv6 loopback: %v", err6)
	}
	// Ready fires only after the IPv6 attempt, so a caller that dials as soon as it
	// is told the lane is up cannot reach ::1 before that listener is bound.
	if cfg.Ready != nil {
		cfg.Ready(ln.Addr())
	}
	srv := &http.Server{
		Handler:           newLimitHandler(cfg.Handler, cfg.MaxInFlight, cfg.BodyReadTimeout),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		// No WriteTimeout: a model stream can run for minutes.
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	logf("mesh chat HTTP endpoint listening at %s for %d allowed user(s)", ln.Addr(), len(cfg.AllowedUIDs))
	allowed := append([]uint32(nil), cfg.AllowedUIDs...)
	if ln6 != nil {
		go func() { _ = srv.Serve(&admitTCPListener{TCPListener: ln6, allowed: allowed, table: table, logf: logf}) }()
	}
	err = srv.Serve(&admitTCPListener{TCPListener: ln, allowed: allowed, table: table, logf: logf})
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
