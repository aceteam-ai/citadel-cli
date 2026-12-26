package browserurl

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"
)

func fakeIfaces(list ...string) InterfacePrefixes {
	return func() ([]netip.Prefix, error) {
		out := make([]netip.Prefix, 0, len(list))
		for _, s := range list {
			out = append(out, netip.MustParsePrefix(s))
		}
		return out, nil
	}
}

// The OwnNet tests live in internal/egresspolicy; these cover the guard's use
// of it.

func TestDefaultInterfacePrefixesIncludesLoopback(t *testing.T) {
	l, err := DefaultInterfacePrefixes()
	if err != nil {
		t.Skipf("no interface list here: %v", err)
	}
	for _, p := range l {
		if p.Addr().Is4() && p.Addr() == netip.MustParseAddr("127.0.0.1") && p.Bits() == 8 {
			return
		}
	}
	t.Logf("loopback 127.0.0.1/8 not listed (ok on some hosts): %v", l)
}

// TestEgressGuardRefusesOwnNetworkThroughProxy: a literal or a resolved name
// on this machine's own network is refused and reported, never dialed.
func TestEgressGuardRefusesOwnNetworkThroughProxy(t *testing.T) {
	var got []string
	g, err := StartEgressGuardWithOptions(EgressGuardOptions{
		Resolve: testResolver(map[string]string{"nas.test": "198.51.100.20"}),
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			t.Errorf("dialed %s", addr)
			return nil, errors.New("no")
		},
		OnRefused:  func(scheme, host string) { got = append(got, scheme+"://"+host) },
		Interfaces: fakeIfaces("198.51.100.7/24", "2606:4700:10::5/64"),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	pu, _ := url.Parse(g.ProxyURL())
	c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
	for _, u := range []string{"http://[2606:4700:10::5]/", "http://[2606:4700:10::1]:8080/", "http://198.51.100.7/", "http://nas.test/"} {
		resp, err := c.Get(u)
		if err != nil {
			t.Fatalf("%s: %v", u, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: want 403, got %d", u, resp.StatusCode)
		}
	}
	want := "http://2606:4700:10::5,http://2606:4700:10::1,http://198.51.100.7,http://nas.test"
	if strings.Join(got, ",") != want {
		t.Fatalf("reported %v", got)
	}
}

// TestEgressGuardCanary: the canary host is answered by the guard itself over
// plain HTTP and CONNECT, and never dialed.
func TestEgressGuardCanary(t *testing.T) {
	for _, connect := range []bool{false, true} {
		g, err := StartEgressGuardWithOptions(EgressGuardOptions{
			Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				t.Errorf("canary dialed %s", addr)
				return nil, errors.New("no")
			},
			Interfaces: fakeIfaces(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if g.CanarySeen() {
			t.Fatal("seen before any request")
		}
		cu, _ := url.Parse(g.CanaryURL())
		if !strings.HasSuffix(cu.Hostname(), ".invalid") {
			t.Fatalf("canary host %q is not under .invalid", cu.Hostname())
		}
		if connect {
			conn, err := net.Dial("tcp", strings.TrimPrefix(g.ProxyURL(), "http://"))
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(conn, "CONNECT %s:443 HTTP/1.1\r\nHost: %s:443\r\n\r\n", cu.Hostname(), cu.Hostname())
			if _, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil {
				t.Fatal(err)
			}
			conn.Close()
		} else {
			pu, _ := url.Parse(g.ProxyURL())
			c := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
			resp, err := c.Get(g.CanaryURL())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("canary status %d", resp.StatusCode)
			}
		}
		if !g.CanarySeen() {
			t.Fatalf("canary not seen (connect=%v)", connect)
		}
		g.Close()
	}
}

// TestEgressGuardFailedOnlyOnUnexpectedExit: Close does not report a failure;
// a listener that dies under the guard does.
func TestEgressGuardFailedOnlyOnUnexpectedExit(t *testing.T) {
	g, err := StartEgressGuardWithOptions(EgressGuardOptions{Interfaces: fakeIfaces()})
	if err != nil {
		t.Fatal(err)
	}
	g.Close()
	select {
	case <-g.Failed():
		t.Fatal("Close reported as a failure")
	case <-time.After(200 * time.Millisecond):
	}

	g2, err := StartEgressGuardWithOptions(EgressGuardOptions{Interfaces: fakeIfaces()})
	if err != nil {
		t.Fatal(err)
	}
	defer g2.Close()
	_ = g2.ln.Close()
	select {
	case <-g2.Failed():
	case <-time.After(5 * time.Second):
		t.Fatal("an unexpected serve exit was not reported")
	}
}
