package browserurl

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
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
	g.HoldTraffic()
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
