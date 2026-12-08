package egressrelay

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"testing"
)

// strictOwn treats only the exact addresses 127.0.0.1, ::1, 0.0.0.0, :: and
// 203.0.113.5 as this node. It does no normalisation of its own, so a mapped
// form is only refused if the relay itself unmaps the address before asking.
func strictOwn() OwnAddrFunc {
	own := map[netip.Addr]bool{}
	for _, s := range []string{"127.0.0.1", "::1", "0.0.0.0", "::", "203.0.113.5"} {
		own[netip.MustParseAddr(s)] = true
	}
	return func(a netip.Addr) (bool, error) { return own[a], nil }
}

func assertNotDialed(t *testing.T, fd *fakeDialer) {
	t.Helper()
	select {
	case addr := <-fd.dialed:
		t.Fatalf("underlying dialer must not be called, was called with %s", addr)
	default:
	}
}

func TestPolicyDialerRefusesOwnAddressOnAnyPortInBothModes(t *testing.T) {
	// 9222 is the legacy co-browse debug port, 45678 an ephemeral one, 443 and
	// 22 ordinary ports: nothing depends on the port.
	var targets []string
	for _, host := range []string{
		"127.0.0.1", "[::1]", "0.0.0.0", "[::]", "[::ffff:127.0.0.1]", "[::ffff:0.0.0.0]",
		"203.0.113.5", "[::ffff:203.0.113.5]",
	} {
		for _, port := range []string{"9222", "45678", "443", "22"} {
			targets = append(targets, host+":"+port)
		}
	}
	for _, lan := range []bool{true, false} {
		for _, target := range targets {
			fd := newFakeDialer()
			dial := PolicyDialer(fd.dial, func() bool { return lan }, strictOwn())
			conn, err := dial(context.Background(), "tcp", target)
			if err == nil {
				conn.Close()
				t.Fatalf("lan=%v: target %s was dialled", lan, target)
			}
			// With allow_lan on only the own-address guard can refuse these. With
			// it off the deny-list may refuse loopback first, but the public own
			// address is let through by the deny-list, so the guard must stop it.
			if lan || strings.Contains(target, "203.0.113.5") {
				if !errors.Is(err, ErrOwnAddress) {
					t.Fatalf("lan=%v target %s: error = %v, want ErrOwnAddress", lan, target, err)
				}
			}
			assertNotDialed(t, fd)
		}
	}
}

func TestPolicyDialerOtherHostsStillReachableWithAllowLAN(t *testing.T) {
	for _, target := range []string{"10.1.2.3:9222", "[fd00::7]:9222", "192.168.7.7:22", "203.0.113.6:443", "100.64.1.2:443"} {
		fd := newFakeDialer()
		dial := PolicyDialer(fd.dial, func() bool { return true }, strictOwn())
		conn, err := dial(context.Background(), "tcp", target)
		if err != nil {
			t.Fatalf("target %s unexpectedly refused: %v", target, err)
		}
		conn.Close()
		if got := <-fd.dialed; got != target {
			t.Fatalf("dialled %q, want %q", got, target)
		}
	}
}

func TestPolicyDialerHostnameChecksEveryAnswerOnAnyPort(t *testing.T) {
	for _, lan := range []bool{true, false} {
		for _, port := range []string{"9222", "45678"} {
			for _, answers := range [][]string{
				{"127.0.0.1"}, {"::1"}, {"8.8.8.8", "127.0.0.1"}, {"8.8.8.8", "::ffff:127.0.0.1"},
				{"8.8.8.8", "203.0.113.5"}, {"0.0.0.0"},
			} {
				stubResolveHost(t, func(context.Context, string) ([]net.IP, error) {
					var out []net.IP
					for _, a := range answers {
						out = append(out, mustParseIP(t, a))
					}
					return out, nil
				})
				fd := newFakeDialer()
				dial := PolicyDialer(fd.dial, func() bool { return lan }, strictOwn())
				conn, err := dial(context.Background(), "tcp", "rebind.example:"+port)
				if err == nil {
					conn.Close()
					t.Fatalf("lan=%v port=%s answers=%v: dialled", lan, port, answers)
				}
				assertNotDialed(t, fd)
			}
		}
	}
}

func TestPolicyDialerHostnameResolvedAndPinnedWithAllowLAN(t *testing.T) {
	resolved := 0
	stubResolveHost(t, func(context.Context, string) ([]net.IP, error) {
		resolved++
		return []net.IP{mustParseIP(t, "8.8.4.4"), mustParseIP(t, "8.8.8.8")}, nil
	})
	fd := newFakeDialer()
	dial := PolicyDialer(fd.dial, func() bool { return true }, strictOwn())
	conn, err := dial(context.Background(), "tcp", "clean.example:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if resolved != 1 {
		t.Fatalf("resolver calls = %d, want 1", resolved)
	}
	if got := <-fd.dialed; got != "8.8.4.4:443" {
		t.Fatalf("dialled %q, want the pinned validated address", got)
	}
}

func TestPolicyDialerOwnAddressErrorRefuses(t *testing.T) {
	own := OwnAddrFunc(func(netip.Addr) (bool, error) { return false, errors.New("interfaces unavailable") })
	fd := newFakeDialer()
	dial := PolicyDialer(fd.dial, func() bool { return true }, own)
	conn, err := dial(context.Background(), "tcp", "10.0.0.8:443")
	if err == nil {
		conn.Close()
		t.Fatal("dialled although own addresses could not be determined")
	}
	if !errors.Is(err, ErrOwnAddress) {
		t.Fatalf("error = %v", err)
	}
	assertNotDialed(t, fd)
}

func TestPolicyDialerRefusesBadPortAndMissingGuard(t *testing.T) {
	for _, target := range []string{"127.0.0.1", "10.0.0.1:0", "10.0.0.1:x", "example.com:70000"} {
		fd := newFakeDialer()
		dial := PolicyDialer(fd.dial, func() bool { return true }, strictOwn())
		if conn, err := dial(context.Background(), "tcp", target); err == nil {
			conn.Close()
			t.Fatalf("target %q must be refused", target)
		}
	}
	fd := newFakeDialer()
	dial := PolicyDialer(fd.dial, func() bool { return true }, nil)
	if conn, err := dial(context.Background(), "tcp", "8.8.8.8:443"); err == nil {
		conn.Close()
		t.Fatal("a missing guard must fail closed")
	}
}

func TestNewRequiresOwnAddr(t *testing.T) {
	_, err := New(Options{
		Dialer:   newFakeDialer().dial,
		Resolver: &MockIdentityResolver{Identity: &PeerIdentity{SameOwner: true}},
	})
	if err == nil {
		t.Fatal("New must refuse a missing OwnAddr")
	}
}
