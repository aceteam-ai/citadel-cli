//go:build linux

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
)

const sandboxFirewallUnit = "/etc/systemd/system/citadel-sandbox-firewall.service"
const sandboxFirewallSudoers = "/etc/sudoers.d/citadel-sandbox-firewall"
const sandboxNftBinary = "/usr/sbin/nft"
const sandboxSystemctlBinary = "/usr/bin/systemctl"

var sandboxFirewallWorkerUser string

var sandboxFirewallUserPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)

// The profile allocates only 10.200.0.0/16. Established replies are needed
// for the host to call a module's static bridge IP. New connections from a
// module to any local listener, including unmanaged listeners, are dropped.
const sandboxFirewallRules = "add table inet citadel_sandbox\n" +
	"add chain inet citadel_sandbox input { type filter hook input priority -200; policy accept; }\n" +
	"add rule inet citadel_sandbox input ct state established,related accept\n" +
	"add rule inet citadel_sandbox input ip saddr 10.200.0.0/16 drop\n"

func sandboxFirewallScript(replace bool) string {
	if replace {
		return "delete table inet citadel_sandbox\n" + sandboxFirewallRules
	}
	return sandboxFirewallRules
}

func sandboxNft(ctx context.Context, stdin string, args ...string) (string, error) {
	bin := sandboxNftBinary
	if os.Geteuid() != 0 {
		bin = "/usr/bin/sudo"
		args = append([]string{"-n", sandboxNftBinary}, args...)
	}
	c := exec.CommandContext(ctx, bin, args...)
	if stdin != "" {
		c.Stdin = strings.NewReader(stdin)
	}
	out, err := c.CombinedOutput()
	return string(out), err
}

// A marker is insufficient: the rule can be flushed after installation. Read
// the live root-owned base chain on every availability and dispatch decision.
func sandboxFirewallReady(ctx context.Context) error {
	out, err := sandboxNft(ctx, "", "list", "chain", "inet", "citadel_sandbox", "input")
	if err != nil {
		return fmt.Errorf("read nftables chain: %w", err)
	}
	return checkSandboxFirewallChain(out)
}

func checkSandboxFirewallChain(out string) error {
	lines := strings.Split(out, "\n")
	var got []string
	for _, line := range lines {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		if line != "" {
			got = append(got, line)
		}
	}
	want := []string{
		"table inet citadel_sandbox {",
		"chain input {",
		"type filter hook input priority -200; policy accept;",
		"ct state established,related accept",
		"ip saddr 10.200.0.0/16 drop",
		"}",
		"}",
	}
	if len(got) != len(want) {
		return errors.New("sandbox host-input firewall chain differs from the required rules")
	}
	for i := range want {
		if got[i] != want[i] {
			return errors.New("sandbox host-input firewall chain differs from the required rules")
		}
	}
	return nil
}

func applySandboxFirewall(ctx context.Context) error {
	if os.Geteuid() != 0 {
		return errors.New("sandbox-firewall apply requires root")
	}
	_, err := sandboxNft(ctx, "", "list", "table", "inet", "citadel_sandbox")
	out, applyErr := sandboxNft(ctx, sandboxFirewallScript(err == nil), "-f", "-")
	if applyErr != nil {
		return fmt.Errorf("apply sandbox host-input firewall: %w: %s", applyErr, strings.TrimSpace(out))
	}
	return sandboxFirewallReady(ctx)
}

func sandboxFirewallUnitText(binary string) string {
	return "[Unit]\nDescription=Citadel sandbox host-input firewall\n" +
		"DefaultDependencies=no\nAfter=local-fs.target\nWants=network-pre.target\n" +
		"Before=network-pre.target docker.socket docker.service\n\n" +
		"[Service]\nType=oneshot\nRemainAfterExit=yes\n" +
		"ExecStart=" + binary + " sandbox-firewall apply\n\n" +
		"[Install]\nWantedBy=multi-user.target\nRequiredBy=docker.service\n"
}

func sandboxFirewallSudoersText(workerUser string) (string, error) {
	if !sandboxFirewallUserPattern.MatchString(workerUser) {
		return "", errors.New("invalid sandbox firewall worker user")
	}
	return workerUser + " ALL=(root) NOPASSWD: /usr/sbin/nft list chain inet citadel_sandbox input\n", nil
}

func writeSandboxFirewallSudoers(text string) error {
	tmp, err := os.CreateTemp(filepath.Dir(sandboxFirewallSudoers), ".citadel-sandbox-firewall-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(text); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o440); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if out, err := exec.Command("/usr/sbin/visudo", "-cf", tmp.Name()).CombinedOutput(); err != nil {
		return fmt.Errorf("validate sandbox firewall sudo rule: %w: %s", err, bytes.TrimSpace(out))
	}
	return os.Rename(tmp.Name(), sandboxFirewallSudoers)
}

func installSandboxFirewall(ctx context.Context, workerUser string) error {
	if os.Geteuid() != 0 {
		return errors.New("sandbox-firewall install requires root")
	}
	sudoers, err := sandboxFirewallSudoersText(workerUser)
	if err != nil {
		return err
	}
	worker, err := user.Lookup(workerUser)
	if err != nil || worker.Uid == "0" {
		return errors.New("sandbox firewall worker user must be an existing non-root account")
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	binary, err = filepath.EvalSymlinks(binary)
	if err != nil {
		return err
	}
	for path := binary; ; path = filepath.Dir(path) {
		fi, statErr := os.Stat(path)
		if statErr != nil {
			return statErr
		}
		stat, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || fi.Mode().Perm()&0o022 != 0 {
			return errors.New("sandbox-firewall binary path must be root-owned and not writable by other users")
		}
		if path == binary && !fi.Mode().IsRegular() {
			return errors.New("sandbox-firewall binary must be a regular file")
		}
		if path == "/" {
			break
		}
	}
	if err := os.WriteFile(sandboxFirewallUnit, []byte(sandboxFirewallUnitText(binary)), 0o644); err != nil {
		return err
	}
	if err := writeSandboxFirewallSudoers(sudoers); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", "citadel-sandbox-firewall.service"}, {"restart", "citadel-sandbox-firewall.service"}} {
		c := exec.CommandContext(ctx, sandboxSystemctlBinary, args...)
		if out, err := c.CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %w: %s", args[0], err, bytes.TrimSpace(out))
		}
	}
	return sandboxFirewallReady(ctx)
}

func init() {
	command := &cobra.Command{Use: "sandbox-firewall", Short: "Install the sandbox host-input firewall", Args: cobra.NoArgs}
	install := &cobra.Command{Use: "install", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return installSandboxFirewall(cmd.Context(), sandboxFirewallWorkerUser)
	}}
	install.Flags().StringVar(&sandboxFirewallWorkerUser, "worker-user", "", "Account running the node worker")
	_ = install.MarkFlagRequired("worker-user")
	command.AddCommand(install)
	command.AddCommand(&cobra.Command{Use: "apply", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return applySandboxFirewall(cmd.Context())
	}})
	rootCmd.AddCommand(command)
}
