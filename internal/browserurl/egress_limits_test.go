package browserurl

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// echoUpstream is a TCP server that echoes every byte back.
func echoUpstream(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

func limitGuard(t *testing.T, o EgressGuardOptions) *EgressGuard {
	t.Helper()
	upstream := echoUpstream(t)
	o.Resolve = testResolver(map[string]string{"public.test": "203.0.113.10"})
	o.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstream)
	}
	g, err := StartEgressGuardWithOptions(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	return g
}

// openTunnel sends a CONNECT and returns the connection and status code.
func openTunnel(t *testing.T, g *EgressGuard) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(g.ProxyURL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := fmt.Fprintf(c, "CONNECT public.test:443 HTTP/1.1\r\nHost: public.test:443\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
	}
	return c, br, resp.StatusCode
}

func echo(t *testing.T, c net.Conn, br *bufio.Reader, msg string) error {
	t.Helper()
	if _, err := io.WriteString(c, msg); err != nil {
		return err
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(br, buf); err != nil {
		return err
	}
	if string(buf) != msg {
		return fmt.Errorf("echo got %q, want %q", buf, msg)
	}
	return nil
}

func TestEgressGuardRefusesPastConnectionCap(t *testing.T) {
	g := limitGuard(t, EgressGuardOptions{MaxConns: 1})
	first, br, code := openTunnel(t, g)
	if code != http.StatusOK {
		t.Fatalf("first tunnel: status %d", code)
	}
	if err := echo(t, first, br, "ping"); err != nil {
		t.Fatal(err)
	}
	if _, _, code := openTunnel(t, g); code != http.StatusServiceUnavailable {
		t.Fatalf("tunnel past the cap: status %d, want 503", code)
	}
	_ = first.Close()
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, _, code := openTunnel(t, g)
		if code == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("slot never freed after the first tunnel closed: status %d", code)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEgressGuardClosesIdleTunnel(t *testing.T) {
	g := limitGuard(t, EgressGuardOptions{IdleTimeout: 300 * time.Millisecond})
	c, br, code := openTunnel(t, g)
	if code != http.StatusOK {
		t.Fatalf("tunnel: status %d", code)
	}
	// Traffic more often than the idle timeout keeps the tunnel open.
	for i := 0; i < 6; i++ {
		if err := echo(t, c, br, "keep"); err != nil {
			t.Fatalf("active tunnel closed after %d round trips: %v", i, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(900 * time.Millisecond)
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(c, "late")
	buf := make([]byte, 4)
	n, err := br.Read(buf)
	if err == nil {
		t.Fatalf("idle tunnel still open: read %q", buf[:n])
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("idle tunnel was not closed by the guard")
	}
}

func TestEgressGuardDefaultLimits(t *testing.T) {
	g := limitGuard(t, EgressGuardOptions{})
	if cap(g.slots) != DefaultEgressMaxConns || g.idle != DefaultEgressIdleTimeout {
		t.Fatalf("defaults: cap=%d idle=%v", cap(g.slots), g.idle)
	}
	if g.srv.IdleTimeout != DefaultEgressIdleTimeout {
		t.Fatalf("kept-alive proxy connections have no idle timeout: %v", g.srv.IdleTimeout)
	}
}

// A mid-session hold drains open tunnels together with their connection slots,
// so a guard that was at its cap serves again as soon as it is reopened.
func TestHoldTrafficReturnsConnectionSlots(t *testing.T) {
	g := limitGuard(t, EgressGuardOptions{MaxConns: 1})
	c, br, code := openTunnel(t, g)
	if code != http.StatusOK {
		t.Fatalf("first tunnel: status %d", code)
	}
	if err := echo(t, c, br, "before"); err != nil {
		t.Fatal(err)
	}
	if err := g.HoldTraffic(); err != nil {
		t.Fatal(err)
	}
	if n := len(g.slots); n != 0 {
		t.Fatalf("%d slots still taken after the hold drained", n)
	}
	if err := echo(t, c, br, "during"); err == nil {
		t.Fatal("a tunnel survived the hold")
	}
	if _, _, code := openTunnel(t, g); code != http.StatusForbidden {
		t.Fatalf("held guard: status %d, want 403", code)
	}
	g.AllowTraffic()
	if _, _, code := openTunnel(t, g); code != http.StatusOK {
		t.Fatalf("reopened guard: status %d, want 200", code)
	}
}

// rawProxy sends head to the guard on its own connection.
func rawProxy(t *testing.T, g *EgressGuard, head string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", strings.TrimPrefix(g.ProxyURL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := io.WriteString(c, head); err != nil {
		t.Fatal(err)
	}
	return c
}

func recvWithin(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// A page that stops reading a response, stops sending a body, or waits for a
// slow dial must not keep a hold from draining (citadel-cli#2733).
func TestHoldTrafficEndsStalledWork(t *testing.T) {
	for _, tc := range []struct {
		name, head string
		slowDial   bool
	}{
		{"unread response", "GET http://public.test/big HTTP/1.1\r\nHost: public.test\r\n\r\n", false},
		{"unsent body", "POST http://public.test/upload HTTP/1.1\r\nHost: public.test\r\nContent-Length: 1000\r\n\r\npart", false},
		{"dialing request", "GET http://public.test/ HTTP/1.1\r\nHost: public.test\r\n\r\n", true},
		{"dialing tunnel", "CONNECT public.test:443 HTTP/1.1\r\nHost: public.test:443\r\n\r\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			busy := make(chan struct{}, 8)
			var hits atomic.Int64
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				switch r.URL.Path {
				case "/big":
					chunk := make([]byte, 1<<20)
					for i := range 256 {
						// The client reads nothing, so this blocks once every
						// buffer on the way is full.
						_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Second))
						if _, err := w.Write(chunk); err != nil {
							if i > 0 {
								busy <- struct{}{}
							}
							<-r.Context().Done()
							return
						}
					}
				case "/upload":
					busy <- struct{}{}
					_, _ = io.Copy(io.Discard, r.Body)
				}
			}))
			t.Cleanup(up.CloseClientConnections)
			var slow atomic.Bool
			slow.Store(tc.slowDial)
			g, err := StartEgressGuardWithOptions(EgressGuardOptions{
				HoldWait: 5 * time.Second,
				Resolve:  testResolver(map[string]string{"public.test": "203.0.113.10"}),
				Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
					if slow.Load() {
						busy <- struct{}{}
						<-ctx.Done()
						return nil, ctx.Err()
					}
					return (&net.Dialer{}).DialContext(ctx, network, up.Listener.Addr().String())
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(g.Close)
			c := rawProxy(t, g, tc.head)
			recvWithin(t, busy, "the request to stall")
			start := time.Now()
			if err := g.HoldTraffic(); err != nil {
				t.Fatalf("hold after %v: %v", time.Since(start), err)
			}
			if n := len(g.slots); n != 0 {
				t.Fatalf("%d slots still taken after the hold", n)
			}
			// The old connection is ended, not left for a later request.
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			_, err = io.Copy(io.Discard, c)
			var ne net.Error
			if tc.head[0] != 'C' && errors.As(err, &ne) && ne.Timeout() {
				t.Fatal("the browser connection outlived the hold")
			}
			// The guard serves again once reopened.
			slow.Store(false)
			before := hits.Load()
			g.AllowTraffic()
			resp, err := http.ReadResponse(bufio.NewReader(rawProxy(t, g, "GET http://public.test/ HTTP/1.1\r\nHost: public.test\r\n\r\n")), nil)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK || hits.Load() != before+1 {
				t.Fatalf("reopened guard: status %d, hits %d to %d", resp.StatusCode, before, hits.Load())
			}
		})
	}
}

// Work that ignores its cancellation makes the hold give up at the bound, and
// the guard then stays shut, even if a caller reopens it.
func TestHoldTrafficFailsClosedAtTheBound(t *testing.T) {
	stuck, release := make(chan struct{}, 1), make(chan struct{})
	var dials atomic.Int64
	g, err := StartEgressGuardWithOptions(EgressGuardOptions{
		HoldWait: 200 * time.Millisecond,
		Resolve: func(context.Context, string) ([]netip.Addr, error) {
			stuck <- struct{}{}
			<-release
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		},
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if ctx.Err() == nil {
				dials.Add(1)
			}
			return nil, errors.New("no upstream")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	rawProxy(t, g, "CONNECT public.test:443 HTTP/1.1\r\nHost: public.test:443\r\n\r\n")
	recvWithin(t, stuck, "the tunnel to stall")
	held := make(chan error, 1)
	go func() { held <- g.HoldTraffic() }()
	// This request waits behind the hold and must never be admitted.
	time.Sleep(50 * time.Millisecond)
	waiting := httptest.NewRecorder()
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		g.ServeHTTP(waiting, httptest.NewRequest(http.MethodGet, "http://public.test/waiting", nil))
	}()
	select {
	case err := <-held:
		if !errors.Is(err, ErrEgressHold) {
			t.Fatalf("hold = %v, want ErrEgressHold", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the hold passed its bound")
	}
	g.AllowTraffic()
	close(release)
	recvWithin(t, waited, "the waiting request")
	if waiting.Code != http.StatusForbidden || dials.Load() != 0 {
		t.Fatalf("after a failed hold: status %d, %d dials", waiting.Code, dials.Load())
	}
	if c, err := net.Dial("tcp", strings.TrimPrefix(g.ProxyURL(), "http://")); err == nil {
		_ = c.Close()
		t.Fatal("the guard still listens after a failed hold")
	}
	if err := g.HoldTraffic(); !errors.Is(err, ErrEgressHold) {
		t.Fatalf("hold on a closed guard = %v", err)
	}
}

// Close must not return while the proxy still accepts connections, even when it
// runs before the server goroutine has started (citadel-cli#2737) or while
// another Close is under way.
func TestCloseReturnsAfterTheListenerStopped(t *testing.T) {
	for i := range 300 {
		g, err := StartEgressGuard(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		addr := strings.TrimPrefix(g.ProxyURL(), "http://")
		open := make(chan bool, 2)
		for range 2 {
			go func() {
				g.Close()
				c, err := net.Dial("tcp", addr)
				if err == nil {
					_ = c.Close()
				}
				open <- err == nil
			}()
		}
		if first, second := <-open, <-open; first || second {
			t.Fatalf("guard %d still accepts connections after Close", i)
		}
		select {
		case <-g.Failed():
			t.Fatal("Close was reported as a server failure")
		default:
		}
	}
}
