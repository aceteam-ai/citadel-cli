package jobs

import (
	"errors"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/egresspolicy"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

func on() bool  { return true }
func off() bool { return false }

// testPublicOnlyPolicy treats 203.0.113.0/24 as this machine's own LAN, so
// the on-link refusal is observable with an address that is otherwise public.
func testPublicOnlyPolicy() *egresspolicy.Policy {
	return egresspolicy.New(egresspolicy.Options{
		AllowIPv6: true,
		Interfaces: func() ([]netip.Prefix, error) {
			return []netip.Prefix{netip.MustParsePrefix("203.0.113.7/24")}, nil
		},
	})
}

// On a public-only node HTTP_PROXY refuses a loopback target even on an
// allowlisted local port, before any connection reaches it. With the
// setting off the same request goes through.
func TestHTTPProxyPublicOnlyRefusesAllowlistedLocalPort(t *testing.T) {
	srv, hits := countingServer(t, "bridge")
	ports := map[int]bool{portOf(t, srv.URL): true}

	_, err := runProxy(t, &HTTPProxyHandler{localPorts: ports, publicOnly: on}, srv.URL+"/health")
	if err == nil || !errors.Is(err, errHTTPProxyDestinationBlocked) {
		t.Fatalf("public-only: want a blocked-destination error, got %v", err)
	}
	if atomic.LoadInt32(hits) != 0 {
		t.Fatal("a request reached the local port on a public-only node")
	}

	if _, err := runProxy(t, &HTTPProxyHandler{localPorts: ports, publicOnly: off}, srv.URL+"/health"); err != nil {
		t.Fatalf("setting off: want the allowlisted port reachable, got %v", err)
	}
}

// The dial check refuses private, mesh, on-link and special-use addresses
// under the public-only policy and admits a public one.
func TestHTTPProxyPublicOnlyDialControl(t *testing.T) {
	own := ownAddrSet{netip.MustParseAddr("203.0.113.7"): true}
	control := guardedDialControl(map[int]bool{8000: true}, own, testPublicOnlyPolicy())
	for _, addr := range []string{
		"10.0.0.5:80", "192.168.1.50:80", "172.16.3.4:443", "100.64.0.9:80",
		"[fd7a:115c:a1e0::9]:80", "[::ffff:192.168.1.50]:80",
		"203.0.113.20:80", // on-link neighbor of this machine
		"127.0.0.1:8000",  // allowlisted local port
	} {
		if err := control("tcp", addr, nil); err == nil || !errors.Is(err, errHTTPProxyDestinationBlocked) {
			t.Errorf("%s: want refused on a public-only node, got %v", addr, err)
		}
	}
	for _, addr := range []string{"93.184.216.34:443", "[2606:4700::1111]:443"} {
		if err := control("tcp", addr, nil); err != nil {
			t.Errorf("%s: public destination must stay allowed: %v", addr, err)
		}
	}
	// Without the policy a private LAN address is still allowed (unchanged).
	if err := guardedDialControl(nil, own, nil)("tcp", "192.168.1.50:80", nil); err != nil {
		t.Fatalf("setting off: private LAN must stay allowed: %v", err)
	}
}

// WEB_FETCH ignores allow_private on a public-only node and refuses before
// any dial.
func TestWebFetchPublicOnlyIgnoresAllowPrivate(t *testing.T) {
	stubInterfaceAddrs(t, []net.Addr{&net.IPAddr{IP: net.ParseIP("192.0.2.200")}}, nil)
	for _, target := range []string{"http://192.168.1.50/", "http://100.64.0.9/", "http://10.1.2.3:8080/"} {
		h := &WebFetchHandler{publicOnly: on}
		_, err := h.Execute(JobContext{}, &nexus.Job{ID: "wf", Type: "WEB_FETCH", Payload: map[string]string{
			"url": target, "allow_private": "true",
		}})
		if err == nil || !errors.Is(err, errBlockedDestination) {
			t.Errorf("%s: want errBlockedDestination on a public-only node, got %v", target, err)
		}
	}
}

// The public-only check runs before the allowIP seam, so the seam cannot
// widen it: a loopback server the seam admits is still refused, and no
// request reaches it.
func TestWebFetchPublicOnlyRunsBeforeAllowIPSeam(t *testing.T) {
	srv, hits := countingServer(t, "lan")
	permissive := func(net.IP, bool) error { return nil }

	h := &WebFetchHandler{allowIP: permissive, publicOnly: on}
	_, err := h.Execute(JobContext{}, &nexus.Job{ID: "wf", Type: "WEB_FETCH", Payload: map[string]string{
		"url": srv.URL, "allow_private": "true",
	}})
	if err == nil || !errors.Is(err, errBlockedDestination) {
		t.Fatalf("want errBlockedDestination, got %v", err)
	}
	if atomic.LoadInt32(hits) != 0 {
		t.Fatal("a request was sent on a public-only node")
	}

	h = &WebFetchHandler{allowIP: permissive, publicOnly: off}
	if _, err := h.Execute(JobContext{}, &nexus.Job{ID: "wf", Type: "WEB_FETCH", Payload: map[string]string{"url": srv.URL}}); err != nil {
		t.Fatalf("setting off: want the request to go through, got %v", err)
	}
}

// The policy checks on-link neighbors too, which BlockedAddr alone reads as
// public.
func TestWebFetchPublicOnlyRefusesOnLink(t *testing.T) {
	stubInterfaceAddrs(t, []net.Addr{&net.IPAddr{IP: net.ParseIP("192.0.2.200")}}, nil)
	h := &WebFetchHandler{publicOnlyPolicy: testPublicOnlyPolicy()}
	if err := h.assertIP(net.ParseIP("203.0.113.20"), true); !errors.Is(err, errBlockedDestination) {
		t.Fatalf("on-link neighbor: want refused, got %v", err)
	}
	if err := h.assertIP(net.ParseIP("93.184.216.34"), false); err != nil {
		t.Fatalf("public destination must stay allowed: %v", err)
	}
}

// Handlers built with no override (as the worker builds them) follow the
// node source cmd installs.
func TestPublicOnlyFollowsNodeSource(t *testing.T) {
	t.Cleanup(func() { SetNodePublicOnlySource(nil) })

	SetNodePublicOnlySource(nil)
	if (&HTTPProxyHandler{}).publicOnlyNow() != nil {
		t.Fatal("no source installed: want the setting off")
	}
	SetNodePublicOnlySource(off)
	if publicOnlyFor(nil) != nil {
		t.Fatal("source reports off: want no policy")
	}
	SetNodePublicOnlySource(on)
	if (&HTTPProxyHandler{}).publicOnlyNow() == nil {
		t.Fatal("source reports on: want the HTTP_PROXY policy")
	}

	srv, hits := countingServer(t, "lan")
	h := &WebFetchHandler{allowIP: func(net.IP, bool) error { return nil }}
	_, err := h.Execute(JobContext{}, &nexus.Job{ID: "wf", Type: "WEB_FETCH", Payload: map[string]string{"url": srv.URL}})
	if !errors.Is(err, errBlockedDestination) || atomic.LoadInt32(hits) != 0 {
		t.Fatalf("source reports on: want WEB_FETCH refused before any request, got %v", err)
	}
}
