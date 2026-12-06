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
	if !lok || !rok || !ra.Unmap().IsLoopback() {
		return false
	}
	uid, err := PeerUID(l.table, netip.AddrPortFrom(la, uint16(local.Port)), netip.AddrPortFrom(ra, uint16(remote.Port)))
	return err == nil && Admit(uid, l.allowed)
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
		return fmt.Errorf("mesh chat HTTP endpoint: listen: %w", err)
	}
	defer ln.Close()
	if a, ok := ln.Addr().(*net.TCPAddr); !ok || !a.IP.Equal(net.IPv4(127, 0, 0, 1)) {
		return ErrNotLoopback
	}
	if cfg.Ready != nil {
		cfg.Ready(ln.Addr())
	}
	srv := &http.Server{
		Handler:           cfg.Handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		// No WriteTimeout: a model stream can run for minutes.
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	logf("mesh chat HTTP endpoint listening at %s for %d allowed user(s)", ln.Addr(), len(cfg.AllowedUIDs))
	err = srv.Serve(&admitTCPListener{TCPListener: ln, allowed: append([]uint32(nil), cfg.AllowedUIDs...), table: table, logf: logf})
	if ctx.Err() != nil || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
