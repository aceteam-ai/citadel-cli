package egresspolicy

import (
	"errors"
	"net/netip"
	"reflect"
	"testing"
)

// hostIfaces stands in for a host on a public LAN, so the own-network cases
// are not also caught by BlockedAddr. Documentation addresses only.
var hostIfaces = fakeIfaces("198.51.100.7/24", "127.0.0.1/8")

// TestPolicyDeniesEveryClass is the hermetic table from the #2510 design:
// every denied class is refused before any dial, and a public address passes.
func TestPolicyDeniesEveryClass(t *testing.T) {
	p := New(Options{Interfaces: hostIfaces})
	for _, tc := range []struct {
		name, addr string
		allow      bool
	}{
		{"rfc1918 10/8", "10.1.2.3", false},
		{"rfc1918 172.16/12", "172.31.255.254", false},
		{"rfc1918 192.168/16", "192.168.1.1", false},
		{"cgnat and mesh", "100.64.0.1", false},
		{"cgnat top", "100.127.255.254", false},
		{"link-local", "169.254.169.254", false},
		{"multicast", "224.0.0.251", false},
		{"multicast top", "239.255.255.250", false},
		{"limited broadcast", "255.255.255.255", false},
		{"reserved", "240.0.0.1", false},
		{"loopback", "127.0.0.1", false},
		{"loopback other", "127.53.0.1", false},
		{"unspecified", "0.0.0.0", false},
		{"this network", "0.1.2.3", false},
		{"benchmarking", "198.18.0.1", false},
		{"ietf protocol", "192.0.0.170", false},
		{"host's own address", "198.51.100.7", false},
		{"host's on-link router", "198.51.100.1", false},
		{"ipv4-mapped private", "::ffff:10.0.0.1", false},
		{"ipv4-mapped public", "::ffff:9.9.9.9", false},
		{"nat64 private", "64:ff9b::a00:1", false},
		{"nat64 public", "64:ff9b::909:909", false},
		{"ipv6 public", "2606:4700:4700::1111", false},
		{"ipv6 loopback", "::1", false},
		{"ipv6 link-local", "fe80::1", false},
		{"invalid", "", false},
		{"public", "9.9.9.9", true},
		{"public next to the host lan", "198.51.101.1", true},
	} {
		var a netip.Addr
		if tc.addr != "" {
			a = netip.MustParseAddr(tc.addr)
		}
		err := p.Check(a)
		if tc.allow && err != nil {
			t.Errorf("%s (%s): denied: %v", tc.name, tc.addr, err)
		}
		if !tc.allow && !errors.Is(err, ErrDenied) {
			t.Errorf("%s (%s): got %v, want ErrDenied", tc.name, tc.addr, err)
		}
	}
}

// TestPolicyIPv6WhenAllowed: with IPv6 on, the classifier still decides, so a
// public IPv6 passes while the special-use forms stay refused.
func TestPolicyIPv6WhenAllowed(t *testing.T) {
	p := New(Options{Interfaces: fakeIfaces("2606:4700:10::5/64"), AllowIPv6: true})
	for addr, allow := range map[string]bool{
		"2606:4700:4700::1111": true,
		"2606:4700:10::1":      false, // own /64
		"fd00::1":              false,
		"::ffff:9.9.9.9":       false, // mapped forms are never dialed as IPv6
		"64:ff9b::a00:1":       false,
		"9.9.9.9":              true,
	} {
		if got := p.Check(netip.MustParseAddr(addr)) == nil; got != allow {
			t.Errorf("%s: allowed=%v, want %v", addr, got, allow)
		}
	}
}

// TestPolicyFailsClosedWithoutInterfaceList: an unreadable interface list
// denies even a public address, since the check cannot tell what is local.
func TestPolicyFailsClosedWithoutInterfaceList(t *testing.T) {
	p := New(Options{Interfaces: func() ([]netip.Prefix, error) { return nil, errors.New("unreadable") }})
	if err := p.Check(netip.MustParseAddr("9.9.9.9")); !errors.Is(err, ErrDenied) {
		t.Fatalf("got %v, want ErrDenied", err)
	}
}

func TestPolicyCheckAddrPort(t *testing.T) {
	p := New(Options{Interfaces: hostIfaces})
	if err := p.CheckAddrPort(netip.MustParseAddrPort("9.9.9.9:443")); err != nil {
		t.Fatalf("public 443: %v", err)
	}
	for _, s := range []string{"9.9.9.9:0", "10.0.0.1:443", "198.51.100.7:53"} {
		if err := p.CheckAddrPort(netip.MustParseAddrPort(s)); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: got %v, want ErrDenied", s, err)
		}
	}
}

// TestPolicyFilterAnswers: DNS answers in denied ranges are stripped, order
// is kept, and a name that only has internal answers resolves to nothing.
func TestPolicyFilterAnswers(t *testing.T) {
	p := New(Options{Interfaces: hostIfaces})
	in := []netip.Addr{
		netip.MustParseAddr("10.0.0.5"),
		netip.MustParseAddr("9.9.9.9"),
		netip.MustParseAddr("100.100.1.2"),
		netip.MustParseAddr("2606:4700:4700::1111"),
		netip.MustParseAddr("1.1.1.1"),
		netip.MustParseAddr("198.51.100.20"),
	}
	got := p.FilterAnswers(in)
	want := []netip.Addr{netip.MustParseAddr("9.9.9.9"), netip.MustParseAddr("1.1.1.1")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := p.FilterAnswers([]netip.Addr{netip.MustParseAddr("100.64.1.1")}); len(got) != 0 {
		t.Fatalf("internal-only name kept answers: %v", got)
	}
}

func BenchmarkPolicyCheck(b *testing.B) {
	p := New(Options{Interfaces: hostIfaces})
	a := netip.MustParseAddr("9.9.9.9")
	b.ReportAllocs()
	for b.Loop() {
		if p.Check(a) != nil {
			b.Fatal("denied")
		}
	}
}

func TestPolicyNAT64OwnNetAndNilReceiver(t *testing.T) {
	p := New(Options{Interfaces: fakeIfaces("198.51.100.7/24"), AllowIPv6: true})
	for _, addr := range []string{"64:ff9b::c633:6407", "64:ff9b::c633:6409%eth0"} {
		if err := p.Check(netip.MustParseAddr(addr)); !errors.Is(err, ErrDenied) {
			t.Errorf("%s: got %v, want ErrDenied", addr, err)
		}
	}
	var absent *Policy
	if err := absent.Check(netip.MustParseAddr("9.9.9.9")); !errors.Is(err, ErrDenied) {
		t.Fatalf("nil policy: got %v, want ErrDenied", err)
	}
	if err := (&Policy{}).Check(netip.MustParseAddr("9.9.9.9")); !errors.Is(err, ErrDenied) {
		t.Fatalf("zero-value policy: got %v, want ErrDenied", err)
	}
}

func TestPolicyFilterAnswersRemovesZone(t *testing.T) {
	p := New(Options{Interfaces: fakeIfaces(), AllowIPv6: true})
	got := p.FilterAnswers([]netip.Addr{netip.MustParseAddr("2606:4700:4700::1111%eth0")})
	want := []netip.Addr{netip.MustParseAddr("2606:4700:4700::1111")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
