package cirunner

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sort"
	"strings"
	"time"
)

// FirewallTable is the nftables table that confines the CI account.
const FirewallTable = "citadel_ci"

// FirewallMarkerPath records that the confinement ruleset was applied this
// boot. It is written by root (the unit's privileged pre-start step) and
// checked by the supervisor before any slot runs.
const FirewallMarkerPath = "/run/citadel-ci-firewall"

// Blocked destinations for everything the CI account sends. Rootless Podman
// egress (pasta or slirp4netns, every network the engine creates, and any
// container a job starts through the engine socket, host network included)
// leaves the node as sockets owned by the CI account or its subordinate ids,
// so one owner-scoped rule covers every slot and every container a job
// starts, not just the slot's own network.
var (
	blockedV4 = []string{
		"0.0.0.0/8",      // this network
		"10.0.0.0/8",     // private LAN
		"100.64.0.0/10",  // shared address space, also the mesh
		"127.0.0.0/8",    // loopback: the node's local relay and status listeners
		"169.254.0.0/16", // link local
		"172.16.0.0/12",  // private LAN
		"192.168.0.0/16", // private LAN
		"224.0.0.0/4",    // multicast
		"240.0.0.0/4",    // reserved and broadcast
	}
	blockedV6 = []string{
		"::1/128",   // loopback
		"fc00::/7",  // unique local, includes the mesh's v6 range
		"fe80::/10", // link local
		"ff00::/8",  // multicast
	}
)

// IDRange is an inclusive uid range.
type IDRange struct{ First, Last uint32 }

// FirewallSpec is what the ruleset depends on.
type FirewallSpec struct {
	// UIDs are the CI account's uid and its subordinate uid range.
	UIDs []IDRange
	// DNSServers may receive DNS (port 53) from the CI account even inside a
	// blocked range, so name resolution keeps working when the node's
	// resolver is a loopback stub or a LAN server. Nothing else is allowed
	// to them.
	DNSServers []netip.Addr
	// OnLink prefixes include public-address LANs that private ranges miss.
	OnLink []netip.Prefix
}

// RenderRuleset returns the nftables script for spec. Applying it replaces
// the table atomically (the leading add-then-delete is the usual idiom for an
// idempotent replace in one transaction).
func RenderRuleset(spec FirewallSpec) (string, error) {
	if len(spec.UIDs) == 0 {
		return "", errors.New("firewall: no uids to confine")
	}
	var uids []string
	for _, r := range spec.UIDs {
		if r.Last < r.First {
			return "", fmt.Errorf("firewall: bad uid range %d-%d", r.First, r.Last)
		}
		if r.First == 0 {
			return "", errors.New("firewall: refusing to confine uid 0")
		}
		if r.First == r.Last {
			uids = append(uids, fmt.Sprint(r.First))
		} else {
			uids = append(uids, fmt.Sprintf("%d-%d", r.First, r.Last))
		}
	}
	dns := append([]netip.Addr(nil), spec.DNSServers...)
	sort.Slice(dns, func(i, j int) bool { return dns[i].Less(dns[j]) })
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %s\n", FirewallTable)
	fmt.Fprintf(&b, "delete table inet %s\n", FirewallTable)
	fmt.Fprintf(&b, "table inet %s {\n", FirewallTable)
	b.WriteString("\tchain output {\n")
	b.WriteString("\t\ttype filter hook output priority filter; policy accept;\n")
	fmt.Fprintf(&b, "\t\tmeta skuid { %s } jump ci_egress\n", strings.Join(uids, ", "))
	b.WriteString("\t}\n")
	b.WriteString("\tchain ci_egress {\n")
	b.WriteString("\t\tip daddr 127.0.0.0/8 meta l4proto { tcp, udp } th dport 53 accept\n")
	b.WriteString("\t\tip6 daddr ::1 meta l4proto { tcp, udp } th dport 53 accept\n")
	seen := map[netip.Addr]bool{}
	for _, a := range dns {
		a = a.Unmap()
		if seen[a] || !a.IsValid() || a.IsUnspecified() {
			continue
		}
		seen[a] = true
		fam := "ip"
		if a.Is6() {
			fam = "ip6"
		}
		fmt.Fprintf(&b, "\t\t%s daddr %s meta l4proto { tcp, udp } th dport 53 accept\n", fam, a)
	}
	// Any address of this node itself, including a public one, so a slot
	// cannot reach the node's own listeners through a non-private address.
	b.WriteString("\t\tfib daddr type local counter reject\n")
	onLink := [2][]string{}
	seenPrefix := map[netip.Prefix]bool{}
	for _, prefix := range spec.OnLink {
		if !prefix.IsValid() {
			return "", errors.New("firewall: invalid on-link prefix")
		}
		if prefix.Addr().Is4In6() {
			return "", errors.New("firewall: mapped on-link prefix")
		}
		prefix = netip.PrefixFrom(prefix.Addr().WithZone(""), prefix.Bits()).Masked()
		if !prefix.IsValid() {
			return "", errors.New("firewall: invalid on-link mask")
		}
		if seenPrefix[prefix] {
			continue
		}
		seenPrefix[prefix] = true
		family := 0
		if prefix.Addr().Is6() {
			family = 1
		}
		onLink[family] = append(onLink[family], prefix.String())
	}
	for family, prefixes := range onLink {
		if len(prefixes) == 0 {
			continue
		}
		sort.Strings(prefixes)
		selector := "ip"
		if family == 1 {
			selector = "ip6"
		}
		fmt.Fprintf(&b, "\t\t%s daddr { %s } counter reject\n", selector, strings.Join(prefixes, ", "))
	}
	fmt.Fprintf(&b, "\t\tip daddr { %s } counter reject\n", strings.Join(blockedV4, ", "))
	fmt.Fprintf(&b, "\t\tip6 daddr { %s } counter reject\n", strings.Join(blockedV6, ", "))
	b.WriteString("\t}\n")
	b.WriteString("}\n")
	return b.String(), nil
}

// RulesetDigest is the hex sha256 of a rendered ruleset, recorded in the
// marker so a stale marker from another ruleset is detectable.
func RulesetDigest(ruleset string) string {
	sum := sha256.Sum256([]byte(ruleset))
	return hex.EncodeToString(sum[:])
}

// ParseSubIDRange finds owner's range in /etc/subuid content.
func ParseSubIDRange(r io.Reader, owner string) (IDRange, bool) {
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Split(strings.TrimSpace(sc.Text()), ":")
		if len(f) != 3 || f[0] != owner {
			continue
		}
		var start, count uint64
		if _, err := fmt.Sscan(f[1], &start); err != nil {
			continue
		}
		if _, err := fmt.Sscan(f[2], &count); err != nil || count == 0 {
			continue
		}
		if start == 0 || start+count-1 > 0xFFFFFFFE {
			continue
		}
		return IDRange{First: uint32(start), Last: uint32(start + count - 1)}, true
	}
	return IDRange{}, false
}

// ResolvConfNameservers returns the nameserver addresses in resolv.conf
// content.
func ResolvConfNameservers(r io.Reader) []netip.Addr {
	var out []netip.Addr
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		host := f[1]
		if i := strings.IndexByte(host, '%'); i >= 0 {
			host = host[:i]
		}
		if a, err := netip.ParseAddr(host); err == nil {
			out = append(out, a)
		}
	}
	return out
}

// ProbeConfinement proves the confinement is in force for the calling
// process right now, not just that it was applied at start: it listens on
// loopback and dials itself. Under the ruleset the dial is rejected. A
// flushed ruleset (the marker survives that) makes the dial succeed, and the
// probe then refuses.
func ProbeConfinement() error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("confinement probe: %w", err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err == nil {
		_ = conn.Close()
		return errors.New("network confinement for the CI account is not in force (loopback is reachable)")
	}
	return nil
}

// CheckFirewallMarker fails closed unless the marker exists, is owned by
// root, is not writable by anyone else, and names a ruleset.
func CheckFirewallMarker(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("network confinement for the CI account is not applied (%v)", err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o022 != 0 {
		return errors.New("network confinement marker is not a root-only regular file")
	}
	if !ownedByRoot(fi) {
		return errors.New("network confinement marker is not owned by root")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(b))) != 64 {
		return errors.New("network confinement marker is malformed")
	}
	return nil
}
