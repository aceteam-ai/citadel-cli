package cirunner

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func prefixes(t *testing.T, s ...string) []netip.Prefix {
	t.Helper()
	out := make([]netip.Prefix, len(s))
	for i, v := range s {
		out[i] = netip.MustParsePrefix(v)
	}
	return out
}

func TestNormalizeHostOnLink(t *testing.T) {
	in := []netip.Prefix{
		netip.MustParsePrefix("203.0.113.7/24"),          // public LAN, masked
		netip.MustParsePrefix("203.0.113.0/24"),          // duplicate after masking
		netip.MustParsePrefix("::ffff:198.51.100.9/120"), // mapped, unmapped to /24
		netip.MustParsePrefix("2001:db8:1::5/64"),
		netip.MustParsePrefix("2001:db8:2::5/16"), // wider than the floor: host only
		netip.MustParsePrefix("192.0.2.9/4"),      // wider than the floor: host only
		netip.MustParsePrefix("127.0.0.1/8"),      // loopback: already blocked
		netip.MustParsePrefix("fe80::1/64"),       // link local: already blocked
		netip.MustParsePrefix("224.0.0.0/4"),      // multicast: already blocked
		netip.MustParsePrefix("0.0.0.0/0"),        // default route never blocks everything
		{},
	}
	got := NormalizeHostOnLink(in)
	want := prefixes(t, "192.0.2.9/32", "198.51.100.0/24", "203.0.113.0/24", "2001:db8:1::/64", "2001:db8:2::5/128")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestHostOnLinkEncodeParseRoundTrip(t *testing.T) {
	p := NormalizeHostOnLink(prefixes(t, "203.0.113.0/24", "2001:db8:1::/64"))
	got, err := ParseHostOnLink(EncodeHostOnLink(p) + "\n")
	if err != nil || !reflect.DeepEqual(got, p) {
		t.Fatalf("round trip = %v, %v", got, err)
	}
	for _, bad := range []string{
		"", "   ", "203.0.113.1/24", "nonsense", "203.0.113.0/24,,", "fe80::%eth0/64",
		"127.0.0.0/8", "2001:db8:1::/64,203.0.113.0/24", "203.0.113.0/24,203.0.113.0/24",
		"0.0.0.0/0", "::ffff:203.0.113.0/120",
	} {
		if _, err := ParseHostOnLink(bad); err == nil {
			t.Errorf("ParseHostOnLink(%q) accepted", bad)
		}
	}
	long := strings.Repeat("203.0.113.0/24,", maxHostOnLink) + "198.51.100.0/24"
	if _, err := ParseHostOnLink(long); err == nil {
		t.Error("an oversized list was accepted")
	}
}

func TestReadHostOnLinkFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if got, err := ReadHostOnLink(filepath.Join(dir, "absent")); got != nil || err != nil {
		t.Fatalf("missing file = %v, %v", got, err)
	}
	path := filepath.Join(dir, "sub", "host-onlink")
	if err := WriteHostOnLink(path, nil); err == nil {
		t.Fatal("an empty list was written")
	}
	if err := WriteHostOnLink(path, prefixes(t, "203.0.113.0/24")); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if string(b) != "203.0.113.0/24\n" {
		t.Fatalf("file = %q", b)
	}
	got, err := ReadHostOnLink(path)
	if os.Geteuid() == 0 {
		if err != nil || len(got) != 1 {
			t.Fatalf("root-owned file = %v, %v", got, err)
		}
	} else if err == nil {
		t.Fatal("a file not owned by root was trusted")
	}
	if err := os.Chmod(path, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadHostOnLink(path); err == nil {
		t.Fatal("a world-writable file was trusted")
	}
}

type egressFakeWSL struct {
	calls [][]string
	fail  map[string]error
}

func (f *egressFakeWSL) Run(args ...string) (string, error) {
	f.calls = append(f.calls, args)
	for key, err := range f.fail {
		if strings.Contains(strings.Join(args, " "), key) {
			return "", err
		}
	}
	return "", nil
}

func (f *egressFakeWSL) AvailableDisk(string) (uint64, error) { return 0, nil }

func TestRefreshWSLEgressAppliesThenProbes(t *testing.T) {
	f := &egressFakeWSL{}
	host := prefixes(t, "203.0.113.7/24", "2001:db8:1::5/64", "127.0.0.1/8")
	if err := RefreshWSLEgress(f, "citadel-ci", host); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"-d", CIDistro, "-u", "root", "--exec", "/usr/local/bin/citadel", "ci-runner", "firewall", "apply", "--host-onlink", "203.0.113.0/24,2001:db8:1::/64"},
		{"-d", CIDistro, "-u", "citadel-ci", "--exec", "/usr/local/bin/citadel", "ci-runner", "firewall", "probe"},
	}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %q", f.calls)
	}
	// Only the dedicated distro, never the WSL VM or its global config.
	for _, c := range f.calls {
		joined := strings.ToLower(strings.Join(c, " "))
		if strings.Contains(joined, "wslconfig") || strings.Contains(joined, "--shutdown") || c[1] != CIDistro {
			t.Fatalf("unexpected wsl.exe call %q", c)
		}
	}
}

func TestRefreshWSLEgressFailsClosed(t *testing.T) {
	host := prefixes(t, "203.0.113.0/24")
	f := &egressFakeWSL{}
	if err := RefreshWSLEgress(f, "citadel-ci", prefixes(t, "127.0.0.1/8")); err == nil || len(f.calls) != 0 {
		t.Fatalf("an empty host list must refuse without running wsl.exe: %v %v", err, f.calls)
	}
	if err := RefreshWSLEgress(f, "root", host); err == nil || len(f.calls) != 0 {
		t.Fatal("the probe must not run as root")
	}
	f = &egressFakeWSL{fail: map[string]error{"apply": errors.New("nft failed")}}
	if err := RefreshWSLEgress(f, "citadel-ci", host); err == nil || len(f.calls) != 1 {
		t.Fatalf("a failed apply must stop before the probe: %v %v", err, f.calls)
	}
	f = &egressFakeWSL{fail: map[string]error{"probe": errors.New("loopback reachable")}}
	if err := RefreshWSLEgress(f, "citadel-ci", host); err == nil || !strings.Contains(err.Error(), "probe") {
		t.Fatalf("a failed probe must refuse: %v", err)
	}
}

type recordingClient struct{ ops []string }

func (r *recordingClient) Call(_ context.Context, req Request) (Response, error) {
	r.ops = append(r.ops, req.Op)
	return Response{OK: true}, nil
}

func TestEgressGuardedClientRefusesArmWhenProbeFails(t *testing.T) {
	inner := &recordingClient{}
	refreshes := 0
	var refreshErr error
	c := EgressGuardedClient{Client: inner, Refresh: func() error { refreshes++; return refreshErr }}
	if _, err := c.Call(context.Background(), Request{Op: OpStatus}); err != nil || refreshes != 0 {
		t.Fatalf("status must pass through without a refresh: %v %d", err, refreshes)
	}
	if _, err := c.Call(context.Background(), Request{Op: OpArm}); err != nil || refreshes != 1 {
		t.Fatalf("arm = %v refreshes=%d", err, refreshes)
	}
	refreshErr = errors.New("probe failed")
	if _, err := c.Call(context.Background(), Request{Op: OpArm}); err == nil {
		t.Fatal("arm was sent after a failed probe")
	}
	if !reflect.DeepEqual(inner.ops, []string{OpStatus, OpArm}) {
		t.Fatalf("supervisor saw %v", inner.ops)
	}
	if _, err := (EgressGuardedClient{Client: inner}).Call(context.Background(), Request{Op: OpArm}); err == nil {
		t.Fatal("an unconfigured refresh must refuse arms")
	}
}

// TestRulesetHostOnLinkKeepsDNS: the host prefixes are rejected, while DNS to
// a resolver inside them (the WSL2 NAT gateway) stays allowed because the
// accept rules come first.
func TestRulesetHostOnLinkKeepsDNS(t *testing.T) {
	out, err := RenderRuleset(FirewallSpec{
		UIDs:       []IDRange{{First: 1001, Last: 1001}},
		DNSServers: []netip.Addr{netip.MustParseAddr("203.0.113.1")},
		OnLink:     prefixes(t, "203.0.113.0/24", "2001:db8:1::/64"),
	})
	if err != nil {
		t.Fatal(err)
	}
	dns := strings.Index(out, "ip daddr 203.0.113.1 meta l4proto { tcp, udp } th dport 53 accept")
	v4 := strings.Index(out, "ip daddr { 203.0.113.0/24 } counter reject")
	v6 := strings.Index(out, "ip6 daddr { 2001:db8:1::/64 } counter reject")
	if dns < 0 || v4 < 0 || v6 < 0 || dns > v4 {
		t.Fatalf("ruleset:\n%s", out)
	}
}

func TestReimageRefusesSupervisorWhenEgressFails(t *testing.T) {
	f := &hostFakeWSL{}
	h, imports, sups := newTestHost(t, f, retainedImageDir(t))
	h.Egress = func() error { return errors.New("probe failed") }
	if err := h.Reimage(context.Background(), "supervisor_start"); err == nil {
		t.Fatal("reimage succeeded with a failed confinement")
	}
	if len(*imports) != 1 || len(*sups) != 0 || h.SupervisorAlive() {
		t.Fatalf("imports=%d sups=%d", len(*imports), len(*sups))
	}
	order := []string{}
	h.Egress = func() error { order = append(order, "egress"); return nil }
	h.StartSupervisor = func() (WSLSupervisor, error) {
		order = append(order, "start")
		return &fakeSupervisor{alive: true}, nil
	}
	if err := h.Reimage(context.Background(), "reset_failed"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(order, []string{"egress", "start"}) {
		t.Fatalf("order = %v", order)
	}
}
