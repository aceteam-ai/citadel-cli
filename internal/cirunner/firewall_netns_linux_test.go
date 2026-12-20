//go:build linux

package cirunner

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The enforcement proof for the confinement ruleset. It applies the real
// rendered ruleset with nft inside a throwaway network namespace (nothing on
// the host is touched), then connects as the CI uid, as a uid from the CI
// account's subordinate range, and as an unrelated uid, to listeners on a
// mesh address, private LAN addresses, loopback and a public control address.
//
// It needs root, nft, unshare and ip, so it runs only when asked:
//
//	go test -c -o /tmp/cirunner.test ./internal/cirunner
//	sudo CITADEL_CI_NETNS_TEST=1 /tmp/cirunner.test -test.run TestFirewallEnforcesInNetns -test.v
const (
	netnsTestEnv  = "CITADEL_CI_NETNS_TEST"
	netnsChildEnv = "CITADEL_CI_NETNS_CHILD"
	testCIUID     = 54321
	testSubFirst  = 600000
	testSubLast   = 665535
	testOtherUID  = 54000
)

func TestFirewallEnforcesInNetns(t *testing.T) {
	if os.Getenv(netnsTestEnv) != "1" {
		t.Skip("set " + netnsTestEnv + "=1 and run as root to apply the ruleset in a throwaway network namespace")
	}
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	for _, bin := range []string{"nft", "unshare", "ip", "bash"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("needs %s", bin)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("unshare", "--net", "--", exe, "-test.run", "^TestFirewallNetnsChild$", "-test.v")
	cmd.Env = append(os.Environ(), netnsChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	t.Logf("netns child:\n%s", out)
	if err != nil {
		t.Fatalf("enforcement check failed: %v", err)
	}
	if !strings.Contains(string(out), "--- PASS: TestFirewallNetnsChild") {
		t.Fatal("child did not run")
	}
}

func TestFirewallNetnsChild(t *testing.T) {
	if os.Getenv(netnsChildEnv) != "1" {
		t.Skip("runs only inside the throwaway namespace")
	}
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	run("ip", "link", "set", "lo", "up")
	addrs := map[string]string{
		"mesh":     "100.64.7.1",
		"lan192":   "192.168.77.1",
		"lan10":    "10.9.9.1",
		"lan172":   "172.20.1.1",
		"public":   "203.0.113.5",
		"mesh-v6":  "fd7a:115c:a1e0::7",
		"loopback": "127.0.0.1",
	}
	for name, a := range addrs {
		if name == "loopback" {
			continue
		}
		if strings.Contains(a, ":") {
			run("ip", "-6", "addr", "add", a+"/128", "dev", "lo", "nodad")
		} else {
			run("ip", "addr", "add", a+"/32", "dev", "lo")
		}
	}
	ruleset, err := RenderRuleset(FirewallSpec{
		UIDs: []IDRange{{First: testCIUID, Last: testCIUID}, {First: testSubFirst, Last: testSubLast}},
	})
	if err != nil {
		t.Fatal(err)
	}
	nft := exec.Command("nft", "-f", "-")
	nft.Stdin = strings.NewReader(ruleset)
	if out, err := nft.CombinedOutput(); err != nil {
		t.Fatalf("nft rejected the rendered ruleset: %v %s", err, out)
	}

	ports := map[string]int{}
	for name, a := range addrs {
		ln, err := net.Listen("tcp", net.JoinHostPort(a, "0"))
		if err != nil {
			t.Fatalf("listen %s: %v", name, err)
		}
		defer ln.Close()
		go acceptAll(ln)
		ports[name] = ln.Addr().(*net.TCPAddr).Port
	}
	// The DNS exception: port 53 on loopback stays reachable.
	dns, err := net.Listen("tcp", "127.0.0.53:53")
	if err != nil {
		t.Fatalf("listen dns: %v", err)
	}
	defer dns.Close()
	go acceptAll(dns)

	connects := func(uid int, addr string, port int) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		ap := netip.AddrPortFrom(netip.MustParseAddr(addr), uint16(port))
		host := ap.Addr().String()
		c := exec.CommandContext(ctx, "bash", "-c", fmt.Sprintf("exec 3<>/dev/tcp/%s/%d", host, port))
		c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(uid)}}
		return c.Run() == nil
	}
	// Every address in this namespace is the node's own, so the "public"
	// address stands for a node's public address: blocked by the local rule
	// even though it is outside every private range. DNS on loopback is the
	// one thing the CI uids still reach, which also proves the accept rules
	// sit ahead of the rejects.
	for _, uid := range []int{testCIUID, testSubFirst + 1001} {
		for name, a := range addrs {
			if connects(uid, a, ports[name]) {
				t.Errorf("uid %d reached %s (%s)", uid, name, a)
			}
		}
		if !connects(uid, "127.0.0.53", 53) {
			t.Errorf("uid %d: DNS on loopback must stay reachable", uid)
		}
	}
	for name, a := range addrs {
		if !connects(testOtherUID, a, ports[name]) {
			t.Errorf("an unrelated uid must not be affected: %s blocked", name)
		}
	}
	// The supervisor's live probe: as root (not confined) it must report the
	// confinement missing; as a confined uid it passes. Run the confined case
	// through a helper process.
	if err := ProbeConfinement(); err == nil {
		t.Error("the probe must fail for an unconfined process")
	}
	exe, _ := os.Executable()
	probe := exec.Command(exe, "-test.run", "^TestFirewallProbeHelper$")
	probe.Env = append(os.Environ(), probeHelperEnv+"=1")
	probe.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: testCIUID, Gid: testCIUID}}
	if out, err := probe.CombinedOutput(); err != nil {
		t.Errorf("the probe must pass for a confined uid: %v %s", err, out)
	}
}

const probeHelperEnv = "CITADEL_CI_PROBE_HELPER"

func TestFirewallProbeHelper(t *testing.T) {
	if os.Getenv(probeHelperEnv) != "1" {
		t.Skip("helper for TestFirewallNetnsChild")
	}
	if err := ProbeConfinement(); err != nil {
		t.Fatal(err)
	}
}

func acceptAll(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_ = c.Close()
	}
}
