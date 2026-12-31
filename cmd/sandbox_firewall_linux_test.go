//go:build linux

package cmd

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func TestSandboxFirewallStartupGuard(t *testing.T) {
	root := &cobra.Command{Use: "citadel"}
	group := &cobra.Command{Use: "sandbox-firewall"}
	root.AddCommand(group)
	for _, name := range []string{"install", "apply", "status"} {
		leaf := &cobra.Command{Use: name}
		group.AddCommand(leaf)
		want := name == "install" || name == "apply"
		if got := isSandboxFirewallCommand(leaf); got != want {
			t.Errorf("firewall %s startup exemption = %t, want %t", name, got, want)
		}
	}
	other := &cobra.Command{Use: "other"}
	root.AddCommand(other)
	otherLeaf := &cobra.Command{Use: "install"}
	other.AddCommand(otherLeaf)
	if isSandboxFirewallCommand(otherLeaf) || isSandboxFirewallCommand(group) {
		t.Fatal("unrelated or parent command bypassed node startup")
	}
}

func TestSandboxFirewallFailClosed(t *testing.T) {
	if !filepath.IsAbs(sandboxSystemctlBinary) {
		t.Fatal("firewall service management must use an absolute systemctl path")
	}
	valid := "table inet citadel_sandbox {\n" +
		"chain input {\n" +
		"type filter hook input priority -200; policy accept;\n" +
		"ct state established,related accept\n" +
		"ip saddr 10.200.0.0/16 drop\n" +
		"}\n}\n"
	if err := checkSandboxFirewallChain(valid); err != nil {
		t.Fatalf("valid firewall refused: %v", err)
	}
	for name, changed := range map[string]string{
		"missing drop":       strings.Replace(valid, "ip saddr 10.200.0.0/16 drop\n", "", 1),
		"accept before drop": strings.Replace(valid, "ip saddr 10.200.0.0/16 drop", "ip saddr 10.200.0.0/16 accept\nip saddr 10.200.0.0/16 drop", 1),
		"wrong subnet":       strings.Replace(valid, "10.200.0.0/16", "10.201.0.0/16", 1),
		"wrong hook":         strings.Replace(valid, "hook input", "hook output", 1),
		"missing state":      strings.Replace(valid, "ct state established,related accept", "accept", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if err := checkSandboxFirewallChain(changed); err == nil {
				t.Fatal("weakened firewall was accepted")
			}
		})
	}
	if !strings.Contains(sandboxFirewallScript(true), "delete table inet citadel_sandbox\nadd table") {
		t.Fatal("replacement must be a single nftables transaction")
	}
	unit := sandboxFirewallUnitText("/usr/bin/citadel")
	if !strings.Contains(unit, "ExecStart=/usr/bin/citadel sandbox-firewall apply") {
		t.Fatal("root-owned unit must apply the firewall")
	}
	for _, directive := range []string{
		"DefaultDependencies=no\n",
		"After=local-fs.target\n",
		"Wants=network-pre.target\n",
		"Before=network-pre.target docker.socket docker.service\n",
		"RequiredBy=docker.service\n",
	} {
		if !strings.Contains(unit, directive) {
			t.Fatalf("firewall unit lacks boot dependency %q", directive)
		}
	}
	sudoers, err := sandboxFirewallSudoersText("citadel-worker")
	if err != nil || sudoers != "citadel-worker ALL=(root) NOPASSWD: /usr/sbin/nft list chain inet citadel_sandbox input\n" {
		t.Fatalf("sudoers probe rule = %q, %v", sudoers, err)
	}
	if _, err := sandboxFirewallSudoersText("worker ALL=(ALL) NOPASSWD: ALL"); err == nil {
		t.Fatal("sudoers input injection accepted")
	}
}
