package cirunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// HostOnLinkPath holds the Windows host's on-link prefixes inside the CI
// distro. In WSL2 NAT mode the guest kernel cannot see the host's LAN, so a
// LAN neighbour on a public address would read as the internet. The host
// writes this file (root, through wsl.exe) and the in-distro firewall merges
// it on every application, including the reset after each job. A plain Linux
// node never has it.
const HostOnLinkPath = "/etc/citadel-ci/host-onlink"

// maxHostOnLink bounds the file and the argument the host passes.
const maxHostOnLink = 256

// Shortest host prefixes blocked whole, matching the egress policy floor: a
// wider on-link route (a VPN covering much of the internet) is narrowed to
// the host's own address, so it cannot silently block most destinations.
const (
	minHostOnLinkBits4 = 8
	minHostOnLinkBits6 = 32
)

// NormalizeHostOnLink keeps the prefixes worth blocking in the guest: unmapped,
// zoneless and masked, without the ranges the ruleset already blocks
// (loopback, link local, multicast, unspecified), narrowed to the floor,
// deduplicated and sorted.
func NormalizeHostOnLink(in []netip.Prefix) []netip.Prefix {
	seen := map[netip.Prefix]bool{}
	var out []netip.Prefix
	for _, p := range in {
		if !p.IsValid() {
			continue
		}
		a := p.Addr().Unmap().WithZone("")
		bits := p.Bits()
		if p.Addr().Is4In6() {
			bits -= 96
		}
		if bits < 0 || a.IsUnspecified() || a.IsLoopback() || a.IsMulticast() || a.IsLinkLocalUnicast() {
			continue
		}
		if a.Is4() && bits < minHostOnLinkBits4 {
			bits = 32
		} else if a.Is6() && bits < minHostOnLinkBits6 {
			bits = 128
		}
		q, err := a.Prefix(bits)
		if err != nil || seen[q] {
			continue
		}
		seen[q] = true
		out = append(out, q)
	}
	sort.Slice(out, func(i, j int) bool {
		if c := out[i].Addr().Compare(out[j].Addr()); c != 0 {
			return c < 0
		}
		return out[i].Bits() < out[j].Bits()
	})
	return out
}

// EncodeHostOnLink is the comma separated form passed on the command line.
// The list is network layout, not a secret.
func EncodeHostOnLink(prefixes []netip.Prefix) string {
	s := make([]string, len(prefixes))
	for i, p := range prefixes {
		s[i] = p.String()
	}
	return strings.Join(s, ",")
}

// ParseHostOnLink accepts only what EncodeHostOnLink writes, after
// normalization: a nonempty list of masked prefixes. Anything else is an
// error, so a damaged list fails closed instead of dropping rules.
func ParseHostOnLink(text string) ([]netip.Prefix, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("host on-link list is empty")
	}
	fields := strings.Split(text, ",")
	if len(fields) > maxHostOnLink {
		return nil, fmt.Errorf("host on-link list has more than %d prefixes", maxHostOnLink)
	}
	out := make([]netip.Prefix, 0, len(fields))
	for _, f := range fields {
		p, err := netip.ParsePrefix(f)
		if err != nil || p != p.Masked() || p.Addr().Zone() != "" || p.Addr().Is4In6() {
			return nil, errors.New("host on-link list holds an invalid prefix")
		}
		out = append(out, p)
	}
	norm := NormalizeHostOnLink(out)
	if len(norm) != len(out) {
		return nil, errors.New("host on-link list is not normalized")
	}
	for i := range norm {
		if norm[i] != out[i] {
			return nil, errors.New("host on-link list is not normalized")
		}
	}
	return out, nil
}

// ReadHostOnLink returns the persisted host prefixes, or nil when the file
// does not exist. A file anyone but root could have written is refused.
func ReadHostOnLink(path string) ([]netip.Prefix, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o022 != 0 || !ownedByRoot(fi) {
		return nil, errors.New("host on-link file is not a root-only regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, maxHostOnLink*64))
	if err != nil {
		return nil, err
	}
	return ParseHostOnLink(string(b))
}

// WriteHostOnLink replaces the persisted list atomically. The caller runs as
// root inside the distro.
func WriteHostOnLink(path string, prefixes []netip.Prefix) error {
	if len(prefixes) == 0 {
		return errors.New("host on-link list is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(EncodeHostOnLink(prefixes) + "\n")
	if err := errors.Join(werr, f.Close()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// wslEgressArgs pushes the host list into the distro and reapplies the
// firewall as root. wslProbeArgs then proves, as the CI account, that the
// ruleset is in force. Neither touches .wslconfig or any other distribution.
func wslEgressArgs(prefixes []netip.Prefix) []string {
	return []string{"-d", CIDistro, "-u", "root", "--exec", "/usr/local/bin/citadel", "ci-runner", "firewall", "apply", "--host-onlink", EncodeHostOnLink(prefixes)}
}

func wslProbeArgs(ciUser string) []string {
	return []string{"-d", CIDistro, "-u", ciUser, "--exec", "/usr/local/bin/citadel", "ci-runner", "firewall", "probe"}
}

// RefreshWSLEgress imports the host's current on-link prefixes into the
// distro's firewall and then runs the confinement probe as the CI account.
// Any failure, an empty list included, is an error: the caller must not
// start or arm a slot.
func RefreshWSLEgress(r WSLRunner, ciUser string, hostPrefixes []netip.Prefix) error {
	prefixes := NormalizeHostOnLink(hostPrefixes)
	if len(prefixes) == 0 {
		return errors.New("no host on-link prefixes to import into the CI distro")
	}
	if len(prefixes) > maxHostOnLink {
		return fmt.Errorf("host has more than %d on-link prefixes", maxHostOnLink)
	}
	if ciUser == "" || ciUser == "root" {
		return errors.New("the confinement probe must run as the CI account")
	}
	if _, err := r.Run(wslEgressArgs(prefixes)...); err != nil {
		return fmt.Errorf("apply host on-link prefixes in the CI distro: %w", err)
	}
	if _, err := r.Run(wslProbeArgs(ciUser)...); err != nil {
		return fmt.Errorf("CI distro confinement probe failed: %w", err)
	}
	return nil
}

// EgressGuardedClient refreshes the guest egress rules before every arm, so a
// host that changed networks since the last import has its current LAN
// blocked before the next job, and a failed confinement probe refuses the
// arm without sending it. Other requests pass through.
type EgressGuardedClient struct {
	Client  SupervisorClient
	Refresh func() error
}

// Call implements SupervisorClient.
func (c EgressGuardedClient) Call(ctx context.Context, req Request) (Response, error) {
	if req.Op == OpArm {
		if c.Refresh == nil {
			return Response{}, errors.New("CI egress refresh is not configured; refusing to arm")
		}
		if err := c.Refresh(); err != nil {
			return Response{}, fmt.Errorf("refusing to arm: %w", err)
		}
	}
	return c.Client.Call(ctx, req)
}
