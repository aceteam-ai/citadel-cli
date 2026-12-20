package cirunner

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testFirewallSpec() FirewallSpec {
	return FirewallSpec{
		UIDs:       []IDRange{{First: 990, Last: 990}, {First: 524288, Last: 589823}},
		DNSServers: []netip.Addr{netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("127.0.0.53"), netip.MustParseAddr("192.168.1.1")},
		OnLink:     []netip.Prefix{netip.MustParsePrefix("2001:db8:1::/64"), netip.MustParsePrefix("203.0.113.0/24")},
	}
}

func TestRenderRulesetGolden(t *testing.T) {
	got, err := RenderRuleset(testFirewallSpec())
	if err != nil {
		t.Fatal(err)
	}
	want := `table inet citadel_ci
delete table inet citadel_ci
table inet citadel_ci {
	chain output {
		type filter hook output priority filter; policy accept;
		meta skuid { 990, 524288-589823 } jump ci_egress
	}
	chain ci_egress {
		ip daddr 127.0.0.0/8 meta l4proto { tcp, udp } th dport 53 accept
		ip6 daddr ::1 meta l4proto { tcp, udp } th dport 53 accept
		ip daddr 127.0.0.53 meta l4proto { tcp, udp } th dport 53 accept
		ip daddr 192.168.1.1 meta l4proto { tcp, udp } th dport 53 accept
		fib daddr type local counter reject
		ip daddr { 203.0.113.0/24 } counter reject
		ip6 daddr { 2001:db8:1::/64 } counter reject
		ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 240.0.0.0/4 } counter reject
		ip6 daddr { ::1/128, fc00::/7, fe80::/10, ff00::/8 } counter reject
	}
}
`
	if got != want {
		t.Fatalf("ruleset drifted:\n%s", got)
	}
	// The acceptance ranges: mesh peers, private LAN, and the local relay on
	// loopback, for v4 and v6.
	for _, r := range []string{"100.64.0.0/10", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "127.0.0.0/8", "fc00::/7", "::1/128", "203.0.113.0/24", "2001:db8:1::/64"} {
		if !strings.Contains(got, r) {
			t.Errorf("ruleset does not block %s", r)
		}
	}
	if len(RulesetDigest(got)) != 64 {
		t.Fatal("digest")
	}
}

func TestRenderRulesetRefusesRoot(t *testing.T) {
	if _, err := RenderRuleset(FirewallSpec{UIDs: []IDRange{{First: 0, Last: 0}}}); err == nil {
		t.Fatal("confining uid 0 would cut off the node itself")
	}
	if _, err := RenderRuleset(FirewallSpec{}); err == nil {
		t.Fatal("an empty spec must not render a no-op ruleset")
	}
	if _, err := RenderRuleset(FirewallSpec{UIDs: []IDRange{{First: 10, Last: 5}}}); err == nil {
		t.Fatal("inverted range accepted")
	}
}

func TestParseSubIDRange(t *testing.T) {
	data := "citadel:100000:65536\ncitadel-ci:524288:65536\nbad:x:1\n"
	r, ok := ParseSubIDRange(strings.NewReader(data), "citadel-ci")
	if !ok || r != (IDRange{First: 524288, Last: 589823}) {
		t.Fatalf("got %+v %v", r, ok)
	}
	if _, ok := ParseSubIDRange(strings.NewReader(data), "nobody"); ok {
		t.Fatal("missing owner found")
	}
}

func TestResolvConfNameservers(t *testing.T) {
	got := ResolvConfNameservers(strings.NewReader("# c\nnameserver 127.0.0.53\nnameserver fe80::1%eth0\nsearch x\nnameserver bogus\n"))
	if len(got) != 2 || got[0].String() != "127.0.0.53" || got[1].String() != "fe80::1" {
		t.Fatalf("got %v", got)
	}
}

func TestCheckFirewallMarkerFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if err := CheckFirewallMarker(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing marker accepted")
	}
	p := filepath.Join(dir, "marker")
	if err := os.WriteFile(p, []byte(strings.Repeat("a", 64)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Written by a non-root test process: must be refused.
	if os.Geteuid() != 0 {
		if err := CheckFirewallMarker(p); err == nil {
			t.Fatal("a marker not owned by root was accepted")
		}
	}
}
