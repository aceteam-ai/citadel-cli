//go:build linux

// cmd/ci_runner_linux.go
//
// The Linux-only halves of the ci-runner role: the one-time root provision
// step (D4), the root firewall step the supervisor unit runs before every
// start, the supervisor itself (run as the CI account), and the worker's
// provisioning-status probe.
package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// ciProvisionState is the worker's static view of the one-time root step.
func ciProvisionState() cirunner.ProvisionState {
	missing := func(detail string) cirunner.ProvisionState {
		return cirunner.ProvisionState{Status: cirunner.ProvisionMissing, Command: cirunner.ProvisionCommand, Detail: detail}
	}
	if _, err := user.Lookup(ciRunnerAccount); err != nil {
		return missing("the CI account does not exist")
	}
	if _, err := os.Stat(ciRunnerUnitPath); err != nil {
		return missing("the CI supervisor unit is not installed")
	}
	g, err := user.LookupGroup(ciHandoffGroup)
	if err != nil {
		return missing("the handoff group does not exist")
	}
	if os.Geteuid() != 0 && !processInGroup(g.Gid) {
		return cirunner.ProvisionState{
			Status: cirunner.ProvisionPendingRestart,
			Detail: "the worker joins the handoff group at its next restart (restart the worker's service manager or reboot)",
		}
	}
	if _, err := os.Stat(ciHandoffSocket); err != nil {
		return cirunner.ProvisionState{Status: cirunner.ProvisionSupervisorDown, Detail: "the CI supervisor is not running"}
	}
	return cirunner.ProvisionState{Status: cirunner.ProvisionReady}
}

func processInGroup(gid string) bool {
	want, err := strconv.Atoi(gid)
	if err != nil {
		return false
	}
	if os.Getegid() == want {
		return true
	}
	groups, err := os.Getgroups()
	if err != nil {
		return false
	}
	for _, g := range groups {
		if g == want {
			return true
		}
	}
	return false
}

// serveCIRunner runs the supervisor. It must run as the CI account, never
// root and never the worker account.
func serveCIRunner(opts ciServeOptions) error {
	if os.Geteuid() == 0 {
		return errors.New("ci-runner serve must run as the CI account, not root")
	}
	me, err := user.Current()
	if err != nil {
		return err
	}
	if me.Username != ciRunnerAccount {
		return fmt.Errorf("ci-runner serve must run as %s (running as %s)", ciRunnerAccount, me.Username)
	}
	worker, err := user.Lookup(opts.WorkerUser)
	if err != nil {
		return fmt.Errorf("look up the worker account: %w", err)
	}
	workerUID, err := strconv.Atoi(worker.Uid)
	if err != nil || workerUID == 0 {
		return errors.New("the worker account must be an unprivileged account")
	}
	if worker.Username == ciRunnerAccount {
		return errors.New("the worker account must not be the CI account")
	}
	group, err := user.LookupGroup(ciHandoffGroup)
	if err != nil {
		return fmt.Errorf("look up the handoff group: %w", err)
	}
	gid, err := strconv.Atoi(group.Gid)
	if err != nil {
		return err
	}
	home := me.HomeDir
	if h := os.Getenv("HOME"); h != "" {
		home = h
	}
	slotsRoot := opts.SlotsRoot
	if slotsRoot == "" {
		slotsRoot = filepath.Join(home, "slots")
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = "/run/user/" + me.Uid
	}
	engineSocket := filepath.Join(runtimeDir, "podman", "podman.sock")
	rt := cirunner.PodmanRuntime()
	preflight := func() error {
		if err := cirunner.CheckFirewallMarker(cirunner.FirewallMarkerPath); err != nil {
			return err
		}
		// The marker only says the ruleset was applied; the probe proves it is
		// still in force for this account (a flushed ruleset keeps the marker).
		if err := cirunner.ProbeConfinement(); err != nil {
			return err
		}
		if err := cirunner.CheckRuntime(rt); err != nil {
			return err
		}
		if fi, err := os.Stat(engineSocket); err != nil || fi.Mode()&os.ModeSocket == 0 {
			return errors.New("the CI account's Podman API socket is not available")
		}
		return nil
	}
	osName, arch := runnerPlatform()
	sup, err := cirunner.NewSupervisor(cirunner.SupervisorConfig{
		Engine: cirunner.NewPodmanEngine(rt), SlotsRoot: slotsRoot, EngineSocket: engineSocket,
		MaxSlots: opts.MaxSlots, Preflight: preflight, OS: osName, Arch: arch,
		Log: func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := sup.Sweep(ctx); err != nil {
		return fmt.Errorf("prepare slots root: %w", err)
	}
	if err := preflight(); err != nil {
		// Keep serving status so the worker can report why; arm refuses.
		fmt.Fprintf(os.Stderr, "ci-runner: slots refused until fixed: %v\n", err)
	}
	srv := &cirunner.HandoffServer{
		Path: ciHandoffSocket, GID: gid, AllowUIDs: []int{workerUID, 0},
		Handle: sup.Handle,
		Log:    func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ctx) }()
	fmt.Fprintf(os.Stderr, "ci-runner: supervisor serving (max %d slots)\n", opts.MaxSlots)
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	sup.Shutdown(60 * time.Second)
	return err
}

// applyCIFirewall installs the CI account's egress confinement. Root only.
func applyCIFirewall(ciUser string) error {
	if os.Geteuid() != 0 {
		return errors.New("ci-runner firewall apply must run as root")
	}
	spec, err := ciFirewallSpec(ciUser)
	if err != nil {
		return err
	}
	ruleset, err := cirunner.RenderRuleset(spec)
	if err != nil {
		return err
	}
	cmd := exec.Command("nft", "-f", "-")
	cmd.Stdin = strings.NewReader(ruleset)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		_ = os.Remove(cirunner.FirewallMarkerPath)
		return fmt.Errorf("apply the CI account's network confinement: %w: %s", err, strings.TrimSpace(out.String()))
	}
	tmp := cirunner.FirewallMarkerPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(cirunner.RulesetDigest(ruleset)+"\n"), 0o644); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, cirunner.FirewallMarkerPath)
}

func ciFirewallSpec(ciUser string) (cirunner.FirewallSpec, error) {
	u, err := user.Lookup(ciUser)
	if err != nil {
		return cirunner.FirewallSpec{}, fmt.Errorf("look up the CI account: %w", err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil || uid == 0 {
		return cirunner.FirewallSpec{}, errors.New("the CI account must be an unprivileged account")
	}
	f, err := os.Open("/etc/subuid")
	if err != nil {
		return cirunner.FirewallSpec{}, err
	}
	sub, ok := cirunner.ParseSubIDRange(f, ciUser)
	f.Close()
	if !ok {
		// Fail closed: without the subordinate range, containers would run
		// as ids the rule does not cover.
		return cirunner.FirewallSpec{}, errors.New("the CI account has no subordinate uid range")
	}
	spec := cirunner.FirewallSpec{UIDs: []cirunner.IDRange{{First: uint32(uid), Last: uint32(uid)}, sub}}
	if rc, err := os.Open("/etc/resolv.conf"); err == nil {
		spec.DNSServers = cirunner.ResolvConfNameservers(rc)
		rc.Close()
	}
	return spec, nil
}

// provisionCIRunner is the one-time root step (D4). It is idempotent.
func provisionCIRunner(opts ciProvisionOptions) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("provisioning the CI runner role needs root: %s", cirunner.ProvisionCommand)
	}
	worker, err := user.Lookup(opts.WorkerUser)
	if err != nil {
		return fmt.Errorf("the worker account %q does not exist; provision the node first (sudo citadel init --provision)", opts.WorkerUser)
	}
	if worker.Uid == "0" || worker.Username == ciRunnerAccount {
		return errors.New("the worker account must be an unprivileged account other than the CI account")
	}
	binary, err := ciTrustedBinary()
	if err != nil {
		return err
	}
	if err := ensureCIPackages(); err != nil {
		return err
	}
	if _, err := user.LookupGroup(ciHandoffGroup); err != nil {
		if err := provisionCommand("groupadd", "--system", ciHandoffGroup); err != nil {
			return err
		}
	}
	ci, err := user.Lookup(ciRunnerAccount)
	if err != nil {
		if err := provisionCommand("useradd", "--system", "--create-home", "--home-dir", ciRunnerHome,
			"--shell", "/usr/sbin/nologin", "--user-group", ciRunnerAccount); err != nil {
			return err
		}
		if ci, err = user.Lookup(ciRunnerAccount); err != nil {
			return err
		}
	}
	if err := verifyCIAccount(ci); err != nil {
		return err
	}
	if err := ensurePodmanSubIDs(ciRunnerAccount); err != nil {
		return err
	}
	for _, member := range []string{ciRunnerAccount, opts.WorkerUser} {
		if err := provisionCommand("usermod", "--append", "--groups", ciHandoffGroup, member); err != nil {
			return err
		}
	}
	if err := ciTightenWorkerHome(worker); err != nil {
		return err
	}
	dropin := "/etc/systemd/system/user@.service.d/50-citadel-delegate.conf"
	if _, err := os.Stat(dropin); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(dropin), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dropin, []byte(podmanDelegateUnit), 0o644); err != nil {
			return err
		}
	}
	for _, c := range [][]string{{"systemctl", "daemon-reload"}, {"loginctl", "enable-linger", ciRunnerAccount}} {
		if err := provisionCommand(c[0], c[1:]...); err != nil {
			return err
		}
	}
	if err := refreshPodmanUserManager(ciRunnerAccount, ci.Uid, ci.HomeDir, nil); err != nil {
		return err
	}
	if err := runAsPodmanUser(ciRunnerAccount, ci.Uid, ci.HomeDir, "systemctl", "--user", "enable", "--now", "podman.socket"); err != nil {
		return err
	}
	if err := runAsPodmanUser(ciRunnerAccount, ci.Uid, ci.HomeDir, "podman", "info"); err != nil {
		return err
	}
	if err := applyCIFirewall(ciRunnerAccount); err != nil {
		return err
	}
	unit := renderCIRunnerUnit(ciUnitSpec{
		Binary: binary, CIUID: ci.Uid, CIHome: ci.HomeDir, WorkerUser: opts.WorkerUser, MaxSlots: opts.MaxSlots,
	})
	if err := os.WriteFile(ciRunnerUnitPath, []byte(unit), 0o644); err != nil {
		return err
	}
	for _, c := range [][]string{{"systemctl", "daemon-reload"}, {"systemctl", "enable", ciRunnerUnitName}, {"systemctl", "restart", ciRunnerUnitName}} {
		if err := provisionCommand(c[0], c[1:]...); err != nil {
			return err
		}
	}
	fmt.Println("CI runner role provisioned.")
	fmt.Println("  The control plane can now enable it as the ci-runner node module; no further root step is needed.")
	fmt.Println("  The worker picks up the handoff group at its next restart; until then the node reports pending_worker_restart.")
	return nil
}

// ciTrustedBinary returns this binary's path for the root unit, refusing a
// binary that anyone but root could replace: the unit's firewall step runs it
// as root on every start.
func ciTrustedBinary() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	for p := exe; ; p = filepath.Dir(p) {
		fi, err := os.Stat(p)
		if err != nil {
			return "", err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 || fi.Mode().Perm()&0o022 != 0 {
			return "", fmt.Errorf("the citadel binary %s (or a parent directory) is not root-owned and root-only writable; install citadel system-wide before provisioning the CI runner role", exe)
		}
		if p == "/" {
			break
		}
	}
	return exe, nil
}

func ensureCIPackages() error {
	var missing []string
	for bin, pkg := range map[string]string{"podman": "podman", "newuidmap": "uidmap", "nft": "nftables"} {
		if _, err := exec.LookPath(bin); err != nil {
			missing = append(missing, pkg)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	pm, err := platform.GetPackageManager()
	if err != nil {
		return err
	}
	if err := pm.Update(); err != nil {
		return err
	}
	if err := pm.Install(missing...); err != nil {
		return fmt.Errorf("install CI runner dependencies: %w", err)
	}
	if err := provisionCommand("apt-cache", "show", "passt"); err == nil {
		_ = pm.Install("passt")
	}
	return nil
}

// verifyCIAccount proves the CI account holds no privilege: not root, no
// privileged group, no sudo grant.
func verifyCIAccount(u *user.User) error {
	if u.Uid == "0" {
		return errors.New("the CI account must not be root")
	}
	groups, err := exec.Command("id", "-nG", ciRunnerAccount).Output()
	if err != nil {
		return fmt.Errorf("inspect the CI account's groups: %w", err)
	}
	for _, g := range strings.Fields(string(groups)) {
		switch g {
		case "sudo", "wheel", "admin", "docker", "lxd", "libvirt", "disk", podmanServiceUser:
			return fmt.Errorf("the CI account belongs to privileged group %s; remove that membership first", g)
		}
	}
	if _, err := exec.LookPath("sudo"); err == nil {
		out, listErr := exec.Command("sudo", "-n", "-l", "-U", ciRunnerAccount).CombinedOutput()
		if !sudoListDeniesAll(string(out), listErr) {
			return errors.New("cannot prove the CI account has no sudo grants")
		}
	}
	return nil
}

// ciTightenWorkerHome removes "other" access from the worker's home, so the
// CI account (and a job that escapes its container into it) cannot read the
// worker's node state, vault or credentials.
func ciTightenWorkerHome(worker *user.User) error {
	fi, err := os.Stat(worker.HomeDir)
	if err != nil {
		return fmt.Errorf("inspect the worker's home: %w", err)
	}
	if fi.Mode().Perm()&0o007 == 0 {
		return nil
	}
	fmt.Printf("Removing other-user access from the worker's home (%s) so the CI account cannot read it.\n", worker.HomeDir)
	return os.Chmod(worker.HomeDir, fi.Mode().Perm()&^0o007)
}
