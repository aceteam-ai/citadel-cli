// cmd/ci_runner.go
//
// The node half of the Citadel-managed CI runner role (citadel-cli#1536,
// slice S1 of #1532). See internal/cirunner for the three-process model.
// This file owns the `citadel ci-runner` commands, the systemd unit, and the
// heartbeat projection. The native module adapter is cmd/ci_runner_module.go;
// the Linux-only root and supervisor steps are cmd/ci_runner_linux.go.
package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cirunner"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/spf13/cobra"
)

// The dedicated CI account and the pieces the one-time root step creates.
const (
	ciRunnerAccount       = "citadel-ci"
	ciRunnerHome          = "/var/lib/citadel-ci"
	ciRunnerSlotsRootPath = "/var/lib/citadel-ci-slots"
	ciHandoffGroup        = "citadel-ci-handoff"
	ciFirewallUnitName    = "citadel-ci-firewall.service"
	ciFirewallUnitPath    = "/etc/systemd/system/" + ciFirewallUnitName
	ciRunnerUnitName      = "citadel-ci-runner.service"
	ciRunnerUnitPath      = "/etc/systemd/system/" + ciRunnerUnitName
	ciHandoffSocket       = cirunner.WSLHandoffSocket
	ciDefaultMaxSlots     = 1
)

var (
	ciRunnerWorkerUser string
	ciRunnerMaxSlots   int
	ciRunnerSlotsRoot  string
	ciRunnerCIUser     string
	ciRunnerHostOnLink string
	ciRunnerJSON       bool
	ciRootfsPath       string
	ciChecksumsPath    string
	ciSignaturePath    string
	ciReleaseTag       string
)

var ciRunnerCmd = &cobra.Command{
	Use:   "ci-runner",
	Short: "Contribute this node's spare capacity as CI runner slots",
	Long: `The ci-runner role runs one ephemeral GitHub Actions runner container per
CI job, under a dedicated account's rootless Podman. The AceTeam control plane
turns the role on and off as a node module (ci-runner) and mints a single-use
runner config for every slot; no registration token is ever handled on the
node.

A Linux node needs a one-time root step before the role can run:

  sudo citadel ci-runner provision

On Windows, provision a dedicated WSL2 distribution from a release-signed
rootfs tarball with --rootfs, --checksums, --signature and --release-tag.
The worker keeps those signed files and re-imports the distro from them at
every supervisor start, after a failed reset and on disable; removing the
module unregisters the distro. 'citadel ci-runner unprovision' removes both.

Enabling and disabling afterwards need no root.`,
}

var ciRunnerProvisionCmd = &cobra.Command{
	Use:   "provision",
	Short: "Prepare the dedicated CI runtime for this platform",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return provisionCIRunner(ciProvisionOptions{WorkerUser: ciRunnerWorkerUser, MaxSlots: ciRunnerMaxSlots, Rootfs: ciRootfsPath, Checksums: ciChecksumsPath, Signature: ciSignaturePath, ReleaseTag: ciReleaseTag})
	},
}

var ciRunnerUnprovisionCmd = &cobra.Command{
	Use: "unprovision", Short: "Remove the dedicated CI WSL2 distribution", Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error { return unprovisionCIRunner() },
}

var ciRunnerServeCmd = &cobra.Command{
	Use:    "serve",
	Short:  "Run the CI slot supervisor (started by the supervisor unit as the CI account)",
	Hidden: true,
	Args:   cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return serveCIRunner(ciServeOptions{WorkerUser: ciRunnerWorkerUser, MaxSlots: ciRunnerMaxSlots, SlotsRoot: ciRunnerSlotsRoot})
	},
}

var ciRunnerFirewallCmd = &cobra.Command{
	Use:    "firewall",
	Short:  "Network confinement for the CI account",
	Hidden: true,
}

var ciRunnerFirewallApplyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Apply the CI account's egress confinement (root; run by the supervisor unit before start)",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("host-onlink") {
			if err := setCIHostOnLink(ciRunnerHostOnLink); err != nil {
				return err
			}
		}
		return applyCIFirewall(ciRunnerCIUser)
	},
}

var ciRunnerFirewallProbeCmd = &cobra.Command{
	Use: "probe", Hidden: true, Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error { return cirunner.ProbeConfinement() },
}
var ciRunnerCheckRuntimeCmd = &cobra.Command{
	Use: "check-runtime", Hidden: true, Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error { return cirunner.CheckRuntime(cirunner.PodmanRuntime()) },
}

var ciRunnerStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the CI slot supervisor's slots and recent jobs",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
		defer cancel()
		resp, err := cirunner.Call(ctx, ciHandoffSocket, cirunner.Request{Op: cirunner.OpStatus})
		if err != nil {
			return fmt.Errorf("the CI supervisor is not reachable (%v); is this node provisioned? (%s)", err, cirunner.ProvisionCommand)
		}
		if !resp.OK || resp.Status == nil {
			return fmt.Errorf("the CI supervisor did not return a live status")
		}
		if ciRunnerJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(resp.Status)
		}
		st := resp.Status
		if st == nil {
			return fmt.Errorf("the CI supervisor returned no status")
		}
		ready := "ready"
		if !st.Ready {
			ready = "not ready: " + st.NotReadyReason
		}
		fmt.Printf("Supervisor: %s (max %d slots)\n", ready, st.MaxSlots)
		for _, s := range st.Slots {
			fmt.Printf("  slot %s  %-8s  %s  %d vCPU %d MiB  %s\n", s.ID, s.State, s.RunnerName, s.VCPU, s.MemoryMB, strings.Join(s.Labels, ","))
		}
		for _, j := range st.Jobs {
			fmt.Printf("  job %s  %s run %d  %s  %s\n", j.RunnerName, j.Repo, j.WorkflowRunID, j.Conclusion, j.FinishedAt.Format(time.RFC3339))
		}
		return nil
	},
}

func init() {
	rootCmd.AddCommand(ciRunnerCmd)
	ciRunnerCmd.AddCommand(ciRunnerProvisionCmd, ciRunnerUnprovisionCmd, ciRunnerServeCmd, ciRunnerFirewallCmd, ciRunnerStatusCmd)
	ciRunnerCmd.AddCommand(ciRunnerCheckRuntimeCmd)
	ciRunnerFirewallCmd.AddCommand(ciRunnerFirewallApplyCmd)
	ciRunnerFirewallCmd.AddCommand(ciRunnerFirewallProbeCmd)
	for _, c := range []*cobra.Command{ciRunnerProvisionCmd, ciRunnerServeCmd} {
		c.Flags().StringVar(&ciRunnerWorkerUser, "worker-user", podmanServiceUser, "account the node worker runs as (the only non-root peer allowed on the handoff socket)")
		c.Flags().IntVar(&ciRunnerMaxSlots, "max-slots", ciDefaultMaxSlots, "supervisor cap on concurrent slots, independent of policy")
	}
	ciRunnerServeCmd.Flags().StringVar(&ciRunnerSlotsRoot, "slots-root", "", "root-owned directory for per-slot work folders")
	ciRunnerProvisionCmd.Flags().StringVar(&ciRootfsPath, "rootfs", "", "signed release WSL2 rootfs tarball")
	ciRunnerProvisionCmd.Flags().StringVar(&ciChecksumsPath, "checksums", "", "release checksums.txt")
	ciRunnerProvisionCmd.Flags().StringVar(&ciSignaturePath, "signature", "", "release checksums.txt.sig")
	ciRunnerProvisionCmd.Flags().StringVar(&ciReleaseTag, "release-tag", "", "release tag bound to the signed checksum file")
	ciRunnerFirewallApplyCmd.Flags().StringVar(&ciRunnerCIUser, "ci-user", ciRunnerAccount, "the CI account to confine")
	ciRunnerFirewallApplyCmd.Flags().StringVar(&ciRunnerHostOnLink, "host-onlink", "", "comma separated host on-link prefixes to persist and block (set by a Windows host for its WSL2 distro)")
	_ = ciRunnerFirewallApplyCmd.Flags().MarkHidden("host-onlink")
	ciRunnerStatusCmd.Flags().BoolVar(&ciRunnerJSON, "json", false, "print the raw supervisor status")
}

// isCIRunnerCommand reports whether cmd is in the `citadel ci-runner` tree.
func isCIRunnerCommand(cmd *cobra.Command) bool {
	for c := cmd; c != nil; c = c.Parent() {
		if c == ciRunnerCmd {
			return true
		}
	}
	return false
}

type ciProvisionOptions struct {
	WorkerUser string
	MaxSlots   int
	Rootfs     string
	Checksums  string
	Signature  string
	ReleaseTag string
}

type ciServeOptions struct {
	WorkerUser string
	MaxSlots   int
	SlotsRoot  string
}

// ciUnitSpec is what the supervisor unit depends on.
type ciUnitSpec struct {
	Binary     string
	CIUID      string
	CIHome     string
	WorkerUser string
	MaxSlots   int
}

// renderCIRunnerUnit renders the root-owned supervisor. The job account has
// no access to its process or its handoff socket directory.
func renderCIRunnerUnit(s ciUnitSpec) string {
	return fmt.Sprintf(`[Unit]
Description=Citadel CI runner supervisor
Documentation=https://github.com/aceteam-ai/citadel-cli
After=network-online.target %[4]s
Wants=network-online.target
Requires=%[4]s
StartLimitIntervalSec=300
StartLimitBurst=5

[Service]
Type=simple
User=root
Group=root
Environment=CITADEL_SERVICE=true
RuntimeDirectory=citadel-ci
RuntimeDirectoryMode=0750
ExecStart=%[1]s ci-runner serve --worker-user %[2]s --max-slots %[3]d
Restart=on-failure
RestartSec=10
KillMode=mixed
TimeoutStopSec=90

[Install]
WantedBy=multi-user.target
`, s.Binary, s.WorkerUser, s.MaxSlots, ciFirewallUnitName)
}

// The firewall must be installed before logind can start the job account's
// lingering user manager, including at boot and on every reset.
func renderCIFirewallUnit(binary, uid string) string {
	return fmt.Sprintf(`[Unit]
Description=Citadel CI job account firewall
Before=user@%[2]s.service
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=%[1]s ci-runner firewall apply --ci-user %[3]s
RemainAfterExit=yes

[Install]
RequiredBy=user@%[2]s.service
`, binary, uid, ciRunnerAccount)
}

// ciStatusFrom projects the controller snapshot onto the heartbeat block.
func ciStatusFrom(s *cirunner.Snapshot) *status.CIStatus {
	if s == nil {
		return nil
	}
	state := s.State
	switch state {
	case cirunner.StateError, cirunner.StateRefused:
		state = cirunner.StateDisabled
	case cirunner.StatePaused:
		// The S0 server has no paused state yet. A guard pause offers no new
		// slot and lets busy ones finish, which is draining while a slot is
		// left and disabled once none is; pause_reasons says why.
		state = cirunner.StateDisabled
		if len(s.Slots) > 0 {
			state = cirunner.StateDraining
		}
	}
	provisioning := "unknown"
	switch s.Provisioning.Status {
	case cirunner.ProvisionReady:
		provisioning = "provisioned"
	case cirunner.ProvisionMissing, cirunner.ProvisionPendingRestart, cirunner.ProvisionSupervisorDown:
		provisioning = "unprovisioned"
	}
	out := &status.CIStatus{
		Role: s.Role, Enabled: s.Enabled, Pools: s.Pools, Site: s.Site, MaxJobs: s.MaxJobs,
		State: state,
		Provisioning: status.CIProvisioning{
			Status: provisioning, Command: s.Provisioning.Command, Detail: s.Provisioning.Detail,
		},
		LastJobFinishedAt: s.LastJobFinishedAt,
		LastError:         s.LastError,
	}
	for _, sl := range s.Slots {
		slotState := sl.State
		if slotState == cirunner.SlotDraining {
			slotState = "stopping"
		}
		out.Slots = append(out.Slots, status.CISlot{
			ID: sl.ID, State: slotState, Kind: "container", RunnerName: sl.RunnerName,
			Labels: sl.Labels, VCPU: sl.VCPU, MemoryMB: sl.MemoryMB,
			ArmedAt: sl.ArmedAt, StartedAt: sl.StartedAt, JobName: sl.JobName,
		})
	}
	for _, j := range s.RecentJobs {
		out.RecentJobs = append(out.RecentJobs, ciJobFactsFrom(j))
	}
	for _, r := range s.PauseReasons {
		pr := status.CIPauseReason{Guard: r.Guard, Reading: r.Reading}
		// The idle guard carries no time: when it paused would say when the
		// person at the desktop came back.
		if !r.Since.IsZero() {
			since := r.Since.UTC()
			pr.Since = &since
		}
		out.PauseReasons = append(out.PauseReasons, pr)
	}
	return out
}

func ciJobFactsFrom(j cirunner.JobFacts) status.CIJobFacts {
	return status.CIJobFacts{
		RunnerID: j.RunnerID, RunnerName: j.RunnerName,
		Repo: j.Repo, WorkflowRunID: j.WorkflowRunID, RunAttempt: j.RunAttempt,
		Job: j.Job, JobID: j.JobID, JobName: j.JobName, Labels: j.Labels,
		OS: j.OS, Arch: j.Arch, SlotVCPU: j.SlotVCPU, SlotMemoryMB: j.SlotMemoryMB, SlotKind: "container",
		StartedAt: j.StartedAt, FinishedAt: j.FinishedAt, Conclusion: j.Conclusion,
	}
}
