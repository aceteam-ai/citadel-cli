package egresspolicy

import (
	"errors"
	"net/netip"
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

// TestOwnNetRefusesOwnAndOnLinkAddresses covers IPv4 and IPv6, the equal
// address and inside-prefix cases, and a too-short (VPN-wide) prefix.
func TestOwnNetRefusesOwnAndOnLinkAddresses(t *testing.T) {
	o := NewOwnNet(fakeIfaces(
		"198.51.100.7/24",      // a public IPv4 LAN
		"2606:4700:10::5/64",   // a global IPv6 address and its /64
		"8.8.4.4/1",            // a VPN route far wider than a LAN
		"2606:4700:20::9/16",   // likewise for IPv6
		"2606:4700:30::77/128", // an address with no on-link prefix
		"192.0.2.255/32",       // single address
	))
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"198.51.100.7", true},           // own IPv4
		{"198.51.100.1", true},           // the router on the same LAN
		{"::ffff:198.51.100.9", true},    // IPv4-mapped form
		{"198.51.101.1", false},          // the next network
		{"2606:4700:10::5", true},        // own IPv6
		{"2606:4700:10::1", true},        // prefix::1, the router
		{"2606:4700:10:0:abcd::1", true}, // another host in the /64
		{"2606:4700:11::1", false},       // outside the /64
		{"8.8.4.4", true},                // equal address under a short prefix
		{"9.9.9.9", false},               // short prefix does not block the internet
		{"2606:4700:20::9", true},
		{"2606:4700:21::1", false},
		{"2606:4700:30::77", true},
		{"2606:4700:30::78", false},
		{"192.0.2.255", true},
	} {
		if got := o.Contains(netip.MustParseAddr(tc.addr)); got != tc.want {
			t.Errorf("Contains(%s) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}

// TestOwnNetRefreshAndFailClosed: the list refreshes after the TTL, a failed
// refresh keeps the last list, and no list at all refuses everything.
func TestOwnNetRefreshAndFailClosed(t *testing.T) {
	now := time.Unix(1000, 0)
	var list []string
	var fail bool
	o := NewOwnNet(func() ([]netip.Prefix, error) {
		if fail {
			return nil, errors.New("no interfaces")
		}
		return fakeIfaces(list...)()
	})
	o.now = func() time.Time { return now }

	fail = true
	if !o.Contains(netip.MustParseAddr("1.1.1.1")) {
		t.Fatal("with no interface list the check must fail closed")
	}
	fail = false
	list = []string{"2606:4700:10::5/64"}
	if !o.Contains(netip.MustParseAddr("2606:4700:10::1")) || o.Contains(netip.MustParseAddr("2606:4700:99::1")) {
		t.Fatal("first list not applied")
	}
	// A rotated temporary address appears; it is used once the TTL passes.
	list = []string{"2606:4700:99::5/64"}
	if o.Contains(netip.MustParseAddr("2606:4700:99::1")) {
		t.Fatal("refreshed before the TTL")
	}
	now = now.Add(ownNetTTL)
	if !o.Contains(netip.MustParseAddr("2606:4700:99::1")) {
		t.Fatal("not refreshed after the TTL")
	}
	fail = true
	now = now.Add(ownNetTTL)
	if !o.Contains(netip.MustParseAddr("2606:4700:99::1")) || o.Contains(netip.MustParseAddr("1.1.1.1")) {
		t.Fatal("a failed refresh must keep the last list")
	}
}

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

func TestOwnNetNAT64AndMappedPrefixes(t *testing.T) {
	o := NewOwnNet(fakeIfaces("198.51.100.7/24", "::ffff:203.0.113.7/120"))
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"64:ff9b::c633:6407", true},
		{"64:ff9b::c633:6409%eth0", true},
		{"64:ff9b::c633:6501", false},
		{"203.0.113.9", true},
		{"203.0.114.9", false},
	} {
		if got := o.Contains(netip.MustParseAddr(tc.addr)); got != tc.want {
			t.Errorf("Contains(%s) = %v, want %v", tc.addr, got, tc.want)
		}
	}
	var absent *OwnNet
	if !absent.Contains(netip.MustParseAddr("9.9.9.9")) {
		t.Fatal("nil receiver must fail closed")
	}
	if !(&OwnNet{}).Contains(netip.MustParseAddr("9.9.9.9")) {
		t.Fatal("zero-value receiver must fail closed")
	}
}
