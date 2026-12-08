package egressrelay

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
)

// strictGuard treats port 9000 as a node service and only the exact addresses
// 127.0.0.1, ::1, 0.0.0.0, :: and 203.0.113.5 as this node. It does no
// normalisation of its own, so a mapped form only gets refused if the relay
// itself unmaps the address before asking.
func strictGuard() OwnGuard {
	own := map[netip.Addr]bool{}
	for _, s := range []string{"127.0.0.1", "::1", "0.0.0.0", "::", "203.0.113.5"} {
		own[netip.MustParseAddr(s)] = true
	}
	return OwnGuard{
		Port: func(p int) bool { return p == 9000 },
		Addr: func(a netip.Addr) (bool, error) { return own[a], nil },
	}
}

func assertRefusedOwn(t *testing.T, dial func() (net.Conn, error), fd *fakeDialer) {
	t.Helper()
	conn, err := dial()
	if err == nil {
		conn.Close()
		t.Fatal("expected the own-service target to be refused")
	}
	if !errors.Is(err, ErrOwnServiceTarget) {
		t.Fatalf("error = %v, want ErrOwnServiceTarget", err)
	}
	select {
	case addr := <-fd.dialed:
		t.Fatalf("underlying dialer must not be called, was called with %s", addr)
	default:
	}
}

func TestPolicyDialerRefusesOwnPortInEveryAddressFormInBothModes(t *testing.T) {
	targets := []string{
		"127.0.0.1:9000", "[::1]:9000", "0.0.0.0:9000", "[::]:9000",
		"[::ffff:127.0.0.1]:9000", "[::ffff:0.0.0.0]:9000",
		"203.0.113.5:9000", "[::ffff:203.0.113.5]:9000",
	}
	for _, lan := range []bool{true, false} {
		for _, target := range targets {
			fd := newFakeDialer()
			dial := PolicyDialer(fd.dial, func() bool { return lan }, strictGuard())
			if lan {
				assertRefusedOwn(t, func() (net.Conn, error) { return dial(context.Background(), "tcp", target) }, fd)
				continue
			}
			// allow_lan off: the deny-list may refuse first (loopback and
			// unspecified), but every form is refused and never dialled. The
			// public own address is the one the deny-list lets through, so it
			// must be the own-port guard that stops it.
			conn, err := dial(context.Background(), "tcp", target)
			if err == nil {
				conn.Close()
				t.Fatalf("allow_lan=false target %s was dialled", target)
			}
			if target == "203.0.113.5:9000" || target == "[::ffff:203.0.113.5]:9000" {
				if !errors.Is(err, ErrOwnServiceTarget) {
					t.Fatalf("target %s: error = %v, want ErrOwnServiceTarget", target, err)
				}
			}
			select {
			case addr := <-fd.dialed:
				t.Fatalf("underlying dialer must not be called, was called with %s", addr)
			default:
			}
		}
	}
}

func TestPolicyDialerOwnAddressOnOtherPortAndOtherAddressOnOwnPortStillAllowedWithAllowLAN(t *testing.T) {
	for _, target := range []string{"127.0.0.1:9001", "203.0.113.5:443", "10.1.2.3:9000", "[fd00::7]:9000"} {
		fd := newFakeDialer()
		dial := PolicyDialer(fd.dial, func() bool { return true }, strictGuard())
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

func TestPolicyDialerHostnameOnOwnPortChecksEveryAnswer(t *testing.T) {
	for _, lan := range []bool{true, false} {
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
			dial := PolicyDialer(fd.dial, func() bool { return lan }, strictGuard())
			conn, err := dial(context.Background(), "tcp", "rebind.example:9000")
			if err == nil {
				conn.Close()
				t.Fatalf("lan=%v answers=%v: hostname resolving to a node address on an own port was dialled", lan, answers)
			}
			select {
			case addr := <-fd.dialed:
				t.Fatalf("lan=%v answers=%v: underlying dialer called with %s", lan, answers, addr)
			default:
			}
		}
	}
}

func TestPolicyDialerHostnameOnOwnPortDialsPinnedAddressWhenClean(t *testing.T) {
	for _, lan := range []bool{true, false} {
		stubResolveHost(t, func(context.Context, string) ([]net.IP, error) {
			return []net.IP{mustParseIP(t, "8.8.4.4"), mustParseIP(t, "8.8.8.8")}, nil
		})
		fd := newFakeDialer()
		dial := PolicyDialer(fd.dial, func() bool { return lan }, strictGuard())
		conn, err := dial(context.Background(), "tcp", "clean.example:9000")
		if err != nil {
			t.Fatalf("lan=%v: unexpected refusal: %v", lan, err)
		}
		conn.Close()
		if got := <-fd.dialed; got != "8.8.4.4:9000" {
			t.Fatalf("lan=%v: dialled %q, want the pinned validated address", lan, got)
		}
	}
}

func TestPolicyDialerHostnameOnOtherPortKeepsPassThroughWithAllowLAN(t *testing.T) {
	stubResolveHost(t, func(context.Context, string) ([]net.IP, error) {
		t.Fatal("resolveHost must not be called for a non-own port with allow_lan on")
		return nil, nil
	})
	fd := newFakeDialer()
	dial := PolicyDialer(fd.dial, func() bool { return true }, strictGuard())
	conn, err := dial(context.Background(), "tcp", "anything.example:443")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if got := <-fd.dialed; got != "anything.example:443" {
		t.Fatalf("dialled %q", got)
	}
}

func TestPolicyDialerOwnAddressErrorRefuses(t *testing.T) {
	guard := strictGuard()
	guard.Addr = func(netip.Addr) (bool, error) { return false, errors.New("interfaces unavailable") }
	fd := newFakeDialer()
	dial := PolicyDialer(fd.dial, func() bool { return true }, guard)
	assertRefusedOwn(t, func() (net.Conn, error) { return dial(context.Background(), "tcp", "10.0.0.8:9000") }, fd)
}

func TestPolicyDialerRefusesBadPortAndUnconfiguredGuard(t *testing.T) {
	for _, target := range []string{"127.0.0.1", "127.0.0.1:0", "127.0.0.1:x", "example.com:70000"} {
		fd := newFakeDialer()
		dial := PolicyDialer(fd.dial, func() bool { return true }, strictGuard())
		if conn, err := dial(context.Background(), "tcp", target); err == nil {
			conn.Close()
			t.Fatalf("target %q must be refused", target)
		}
	}
	fd := newFakeDialer()
	dial := PolicyDialer(fd.dial, func() bool { return true }, OwnGuard{})
	if conn, err := dial(context.Background(), "tcp", "8.8.8.8:443"); err == nil {
		conn.Close()
		t.Fatal("an unconfigured guard must fail closed")
	}
}

func TestNewRequiresOwnGuard(t *testing.T) {
	for _, g := range []OwnGuard{{}, {Port: strictGuard().Port}, {Addr: strictGuard().Addr}} {
		_, err := New(Options{
			Dialer:   newFakeDialer().dial,
			Resolver: &MockIdentityResolver{Identity: &PeerIdentity{SameOwner: true}},
			Own:      g,
		})
		if err == nil {
			t.Fatal("New must refuse an incomplete OwnGuard")
		}
	}
}
