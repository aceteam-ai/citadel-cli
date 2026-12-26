//go:build linux

// cmd/ci_runner_linux.go
//
// The Linux-only halves of the ci-runner role: the one-time root provision
// step (D4), the root firewall step before the CI user manager,
// the root-owned supervisor, and the worker's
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

	"golang.org/x/sys/unix"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/egresspolicy"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/spf13/cobra"
)

func init() {
	ciRunnerCmd.AddCommand(&cobra.Command{
		Use: "rpc-stdin", Hidden: true, Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return errors.New("ci-runner rpc-stdin requires root")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()
			return cirunner.BridgeStdin(ctx, os.Stdin, os.Stdout)
		},
	})
}

func unprovisionCIRunner() error { return cirunner.ErrUnsupportedPlatform }

// ciSupervisorClient: a Linux node reads its own on-link routes at every
// firewall application, so arms need no host refresh.
func ciSupervisorClient() cirunner.SupervisorClient {
	return cirunner.SocketClient{Path: ciHandoffSocket}
}

// ciRuntimeHooks: a Linux node resets its job account in place and has no
// runtime image to re-import or remove.
func ciRuntimeHooks() (func(context.Context, string) error, func(context.Context) error) {
	return nil, nil
}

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

// serveCIRunner runs the supervisor as root, separately from the job account.
func serveCIRunner(opts ciServeOptions) error {
	if opts.MaxSlots != 1 {
		return errors.New("CI runner pilot requires exactly one slot")
	}
	if os.Geteuid() != 0 {
		return errors.New("ci-runner serve must run as root, separate from the job account")
	}
	ci, err := user.Lookup(ciRunnerAccount)
	if err != nil {
		return err
	}
	ciUID, err := strconv.Atoi(ci.Uid)
	if err != nil || ciUID == 0 {
		return errors.New("the CI account must be unprivileged")
	}
	ciGID, err := strconv.Atoi(ci.Gid)
	if err != nil {
		return err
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
	home := ci.HomeDir
	slotsRoot := opts.SlotsRoot
	if slotsRoot == "" {
		slotsRoot = ciRunnerSlotsRootPath
	}
	if slotsRoot != ciRunnerSlotsRootPath {
		return errors.New("CI slots root must use the root-owned path")
	}
	runtimeDir := "/run/user/" + ci.Uid
	engineSocket := filepath.Join(runtimeDir, "podman", "podman.sock")
	rt := cirunner.PodmanRuntime()
	preflight := func() error {
		if err := cirunner.CheckFirewallMarker(cirunner.FirewallMarkerPath); err != nil {
			return err
		}
		// The marker only says the ruleset was applied; the probe proves it is
		// still in force for this account (a flushed ruleset keeps the marker).
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		probeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := ciUserCommand(probeCtx, ci, binary, "ci-runner", "firewall", "probe"); err != nil {
			return err
		}
		if _, err := ciUserCommand(probeCtx, ci, binary, "ci-runner", "check-runtime"); err != nil {
			return err
		}
		if fi, err := os.Stat(engineSocket); err != nil || fi.Mode()&os.ModeSocket == 0 {
			return errors.New("the CI account's Podman API socket is not available")
		}
		return nil
	}
	osName, arch := runnerPlatform()
	sup, err := cirunner.NewSupervisor(cirunner.SupervisorConfig{
		Engine: cirunner.NewPodmanEngineForUser(rt, uint32(ciUID), uint32(ciGID), home), SlotsRoot: slotsRoot, EngineSocket: engineSocket,
		Reset:   func(ctx context.Context) error { return resetCIAccount(ctx, ci, slotsRoot) },
		SlotUID: ciUID, SlotGID: ciGID,
		MaxSlots: 1, Preflight: preflight, OS: osName, Arch: arch,
		Log: func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := sup.Sweep(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "ci-runner: reset at start failed; slots refused: %v\n", err)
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
	fmt.Fprintln(os.Stderr, "ci-runner: supervisor serving (max 1 slot)")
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
	// Refresh local routes and interface masks for every application, including
	// resets after network changes.
	spec.OnLink, err = egresspolicy.DefaultInterfacePrefixes()
	if err != nil {
		return fmt.Errorf("read on-link prefixes for CI confinement: %w", err)
	}
	// Inside the WSL2 distro the Windows host's LAN is invisible to this
	// kernel; the host persists its prefixes here. A damaged file fails closed.
	host, err := cirunner.ReadHostOnLink(cirunner.HostOnLinkPath)
	if err != nil {
		return fmt.Errorf("read host on-link prefixes for CI confinement: %w", err)
	}
	spec.OnLink = append(spec.OnLink, host...)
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

// setCIHostOnLink persists the Windows host's on-link prefixes, passed in by
// the host through wsl.exe, before the firewall is applied. Root only.
func setCIHostOnLink(list string) error {
	if os.Geteuid() != 0 {
		return errors.New("ci-runner firewall apply --host-onlink must run as root")
	}
	prefixes, err := cirunner.ParseHostOnLink(list)
	if err != nil {
		return err
	}
	return cirunner.WriteHostOnLink(cirunner.HostOnLinkPath, prefixes)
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
	if opts.MaxSlots != 1 {
		return errors.New("CI runner pilot requires exactly one slot")
	}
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
	if err := denyCIScheduledJobs(); err != nil {
		return err
	}
	if ci.HomeDir != ciRunnerHome {
		return errors.New("CI account has an unexpected home directory")
	}
	// Stop an earlier CI-UID supervisor before revoking its handoff group and
	// wiping its account. The new root-owned unit is started only after reset.
	if _, err := os.Stat(ciRunnerUnitPath); err == nil {
		if err := provisionCommand("systemctl", "stop", ciRunnerUnitName); err != nil {
			return err
		}
	}
	if err := ensurePodmanSubIDs(ciRunnerAccount); err != nil {
		return err
	}
	if err := provisionCommand("usermod", "--append", "--groups", ciHandoffGroup, opts.WorkerUser); err != nil {
		return err
	}
	// An older provisioner added the job account to this group. Remove that
	// membership before the root-owned socket can carry a JIT config.
	groups, err := ci.GroupIds()
	if err != nil {
		return err
	}
	handoffGroup, err := user.LookupGroup(ciHandoffGroup)
	if err != nil {
		return err
	}
	for _, groupID := range groups {
		if groupID == handoffGroup.Gid {
			if err := provisionCommand("gpasswd", "-d", ciRunnerAccount, ciHandoffGroup); err != nil {
				return err
			}
			break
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
	firewallUnit := renderCIFirewallUnit(binary, ci.Uid)
	if err := os.WriteFile(ciFirewallUnitPath, []byte(firewallUnit), 0o644); err != nil {
		return err
	}
	// RequiredBy=user@UID.service is installed before linger may start a
	// user unit. The old manager is stopped during the initial reset.
	for _, c := range [][]string{{"systemctl", "daemon-reload"}, {"systemctl", "enable", ciFirewallUnitName}, {"systemctl", "restart", ciFirewallUnitName}} {
		if err := provisionCommand(c[0], c[1:]...); err != nil {
			return err
		}
	}
	if err := resetCIAccount(context.Background(), ci, ciRunnerSlotsRootPath); err != nil {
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

// resetCIAccount is the root-owned boundary between jobs. The job UID is
// terminated before its writable storage is deleted. A reset error must keep
// the supervisor unready, so callers must not ignore it.
func resetCIAccount(ctx context.Context, ci *user.User, slotsRoot string) error {
	if os.Geteuid() != 0 {
		return errors.New("CI account reset requires root")
	}
	if ci.Username != ciRunnerAccount || ci.HomeDir != ciRunnerHome || slotsRoot != ciRunnerSlotsRootPath {
		return errors.New("CI account reset refused unexpected paths or identity")
	}
	uid, err := strconv.Atoi(ci.Uid)
	if err != nil || uid <= 0 {
		return errors.New("CI account reset refused invalid uid")
	}
	gid, err := strconv.Atoi(ci.Gid)
	if err != nil || gid <= 0 {
		return errors.New("CI account reset refused invalid gid")
	}
	// Do not run Podman against the job-writable home before termination. A
	// malicious containers.conf can launch helper code in the supervisor unit.
	// Stop the user manager and every process with any CI or subordinate uid
	// first; wiping storage below removes all containers, pods and volumes.
	if out, err := ciResetCommand(ctx, "loginctl", "disable-linger", ciRunnerAccount); err != nil {
		return fmt.Errorf("disable CI linger: %w: %s", err, strings.TrimSpace(string(out)))
	}
	// Kill the job cgroup before waiting on the user manager's graceful stop.
	if err := killCIUserCgroup(ci.Uid); err != nil {
		return err
	}
	if err := killCIProcesses(ctx, ci); err != nil {
		return err
	}
	if out, err := ciResetCommand(ctx, "systemctl", "stop", "user@"+ci.Uid+".service"); err != nil {
		return fmt.Errorf("stop CI user manager: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if _, err := ciResetCommand(ctx, "loginctl", "show-user", ciRunnerAccount); err == nil {
		if out, err := ciResetCommand(ctx, "loginctl", "terminate-user", ciRunnerAccount); err != nil {
			return fmt.Errorf("terminate CI user manager: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if err := killCIProcesses(ctx, ci); err != nil {
		return err
	}
	if err := clearCIScheduledJobs(ctx, ci, liveCIScheduleCommands(ci)); err != nil {
		return err
	}
	if err := killCIProcesses(ctx, ci); err != nil {
		return err
	}
	for _, path := range []string{ciRunnerHome, ciRunnerSlotsRootPath, "/run/user/" + ci.Uid} {
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove CI account state: %w", err)
		}
	}
	if err := os.MkdirAll(ciRunnerHome, 0o700); err != nil {
		return err
	}
	if err := os.Chown(ciRunnerHome, uid, gid); err != nil {
		return err
	}
	if err := os.Chmod(ciRunnerHome, 0o700); err != nil {
		return err
	}
	// The job UID may traverse this parent for bind mounts, but may never
	// replace it or plant a symlink for the root supervisor to follow.
	if err := os.MkdirAll(slotsRoot, 0o711); err != nil {
		return err
	}
	if err := os.Chown(slotsRoot, 0, 0); err != nil {
		return err
	}
	if err := os.Chmod(slotsRoot, 0o711); err != nil {
		return err
	}
	// Apply directly: restarting a RequiredBy unit would stop this supervisor
	// during its own startup reset.
	if err := applyCIFirewall(ciRunnerAccount); err != nil {
		return fmt.Errorf("reapply CI firewall: %w", err)
	}
	for _, args := range [][]string{
		{"loginctl", "enable-linger", ciRunnerAccount},
		{"systemctl", "start", "user@" + ci.Uid + ".service"},
	} {
		out, err := ciResetCommand(ctx, args[0], args[1:]...)
		if err != nil {
			return fmt.Errorf("restart isolated CI account: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if _, err := ciUserCommand(ctx, ci, "systemctl", "--user", "enable", "--now", "podman.socket"); err != nil {
		return err
	}
	for _, args := range [][]string{{"ps", "--all", "--quiet"}, {"pod", "ps", "--all", "--quiet"}, {"volume", "ls", "--quiet"}, {"images", "--quiet"}} {
		out, err := ciUserCommand(ctx, ci, append([]string{"podman"}, args...)...)
		if err != nil {
			return fmt.Errorf("verify empty CI engine: %w: %s", err, strings.TrimSpace(string(out)))
		}
		if strings.TrimSpace(string(out)) != "" {
			return errors.New("CI engine still contains job resources after reset")
		}
	}
	return nil
}

func ciResetCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second
	return cmd.CombinedOutput()
}

func killCIUserCgroup(uid string) error {
	path := filepath.Join("/sys/fs/cgroup/user.slice", "user-"+uid+".slice", "cgroup.kill")
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open CI user cgroup kill: %w", err)
	}
	defer f.Close()
	if _, err := f.WriteString("1"); err != nil {
		return fmt.Errorf("kill CI user cgroup: %w", err)
	}
	return nil
}

// killCIProcesses covers the account uid and its full subordinate range.
// Matching all four Linux Uid fields catches a process that retained only a
// saved CI uid and could switch back after a later job starts. Pidfds avoid
// signalling an unrelated process if a PID is reused between scan and kill.
func killCIProcesses(ctx context.Context, ci *user.User) error {
	spec, err := ciFirewallSpec(ci.Username)
	if err != nil {
		return err
	}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for {
		pids, err := ciProcessPIDs(spec.UIDs)
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			return nil
		}
		for _, pid := range pids {
			fd, err := unix.PidfdOpen(pid, 0)
			if errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				return fmt.Errorf("open CI process pidfd: %w", err)
			}
			// A PID may have been reused between the scan and pidfd_open.
			status, readErr := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "status"))
			if errors.Is(readErr, os.ErrNotExist) || (readErr == nil && !ciStatusHasUID(status, spec.UIDs)) {
				_ = unix.Close(fd)
				continue
			}
			if readErr != nil {
				_ = unix.Close(fd)
				return fmt.Errorf("recheck CI process identity: %w", readErr)
			}
			err = unix.PidfdSendSignal(fd, syscall.SIGKILL, nil, 0)
			_ = unix.Close(fd)
			if err != nil && !errors.Is(err, syscall.ESRCH) {
				return fmt.Errorf("kill CI process: %w", err)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("CI account processes remain after reset")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func ciProcessPIDs(ranges []cirunner.IDRange) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("scan CI processes: %w", err)
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "status"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read CI process status: %w", err)
		}
		if ciStatusHasUID(data, ranges) {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func ciStatusHasUID(status []byte, ranges []cirunner.IDRange) bool {
	for _, line := range bytes.Split(status, []byte{'\n'}) {
		if !bytes.HasPrefix(line, []byte("Uid:")) {
			continue
		}
		fields := bytes.Fields(line)
		if len(fields) != 5 {
			return false
		}
		for _, field := range fields[1:] {
			uid, err := strconv.ParseUint(string(field), 10, 32)
			if err != nil {
				return false
			}
			for _, r := range ranges {
				if uint32(uid) >= r.First && uint32(uid) <= r.Last {
					return true
				}
			}
		}
		return false
	}
	return false
}

func ciUserCommand(ctx context.Context, ci *user.User, args ...string) ([]byte, error) {
	cmd := newCIUserCommand(ctx, ci, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("CI account command %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func newCIUserCommand(ctx context.Context, ci *user.User, args ...string) *exec.Cmd {
	prefix := []string{"--scope", "--quiet", "--collect", "--slice=user-" + ci.Uid + ".slice",
		"--uid=" + ci.Uid, "--gid=" + ci.Gid, "--setenv=HOME=" + ci.HomeDir,
		"--setenv=XDG_RUNTIME_DIR=/run/user/" + ci.Uid,
		"--setenv=DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/" + ci.Uid + "/bus", "--"}
	cmd := exec.CommandContext(ctx, "systemd-run", append(prefix, args...)...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	return cmd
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
