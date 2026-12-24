// cmd/harness.go
//
// `citadel harness list` shows the coding harnesses in the embedded registry
// (internal/harnessregistry, citadel-cli#2204) and whether each is installed on
// this machine. It is read-only: it writes no config and launches no harness
// beyond the bounded `<binary> --version` that internal/agentsprobe already
// runs for vendor CLIs.
package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/agentsprobe"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/spf13/cobra"
)

// harnessListTimeout bounds the whole listing: one bounded --version exec per
// registry entry, sequential.
const harnessListTimeout = 60 * time.Second

// harnessListDeps are the seams newHarnessListCommand runs on, so tests never
// resolve real users or node directories and never exec a real binary.
type harnessListDeps struct {
	registry func() (*harnessregistry.Registry, error)
	uid      func() int
	resolve  func() (agentsprobe.Target, error)
	probe    func(ctx context.Context, binary string, opts agentsprobe.Options) (agentsprobe.BinaryProbe, error)
}

func liveHarnessListDeps() harnessListDeps {
	return harnessListDeps{
		registry: harnessregistry.Default,
		uid:      os.Getuid,
		resolve: func() (agentsprobe.Target, error) {
			// Same owner signal the worker's vendor-agent probe uses. The manifest
			// override is deliberately not read: loading it can self-heal config
			// files, and this command is read-only.
			return agentsprobe.ResolveTargetUserForNode(agentsprobe.ResolveInputs{
				StateDir:      network.GetStateDir(),
				NodeConfigDir: network.GetNodeConfigDir(),
				SudoUser:      os.Getenv("SUDO_USER"),
				ProcessUID:    os.Getuid(),
			})
		},
		probe: agentsprobe.ProbeBinary,
	}
}

// harnessProbeFunc builds the registry probe function. agentsprobe.OptionsForUID
// owns the privilege rule: as root the target user is resolved and the exec drops
// to it, and if no target resolves nothing is run (a root exec of a
// user-writable binary would be a local privilege escalation).
func harnessProbeFunc(d harnessListDeps) harnessregistry.ProbeFunc {
	opts, optsErr := agentsprobe.OptionsForUID(d.uid(), d.resolve)
	return func(ctx context.Context, binary string) (harnessregistry.Probe, error) {
		if optsErr != nil {
			return harnessregistry.Probe{}, errors.New("probe target user could not be resolved; nothing was run")
		}
		res, err := d.probe(ctx, binary, opts)
		if err != nil {
			return harnessregistry.Probe{}, err
		}
		p := harnessregistry.Probe{Installed: res.Installed, Version: res.Version}
		if res.VersionError != "" {
			p.Note = res.VersionError
		}
		return p, nil
	}
}

func newHarnessCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "harness",
		Short: "Coding harnesses citadel knows how to run",
	}
	c.AddCommand(newHarnessListCommand(liveHarnessListDeps()))
	c.AddCommand(newHarnessSeatCommand(resolveSeatCLIOwner))
	return c
}

func newHarnessListCommand(d harnessListDeps) *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "list",
		Short: "List registry harnesses and whether they are installed",
		Long: `Lists every harness in the embedded harness registry: its wire protocol,
whether it can be pointed at the AceTeam gateway (or authenticates with its own
signed-in seat instead), how many registry facts are
still marked VERIFY, and whether it is installed here with a version the
registry has tested.

The command writes no configuration, starts no harness and skips the usual
startup work (no CA trust setup, update repair or update check); the only exec
is a bounded
"<binary> --version". When run as root, that exec drops to the node owner's
account, and nothing is run if that account cannot be resolved. Root with no
drop refuses a binary that is not root-owned or is writable by others. A missing
binary or an untested version is reported, not an error.`,
		Example: `  citadel harness list
  citadel harness list --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			reg, err := d.registry()
			if err != nil {
				return err
			}
			parent := cmd.Context()
			if parent == nil {
				parent = context.Background()
			}
			ctx, cancel := context.WithTimeout(parent, harnessListTimeout)
			defer cancel()
			rows := harnessregistry.List(ctx, reg, harnessProbeFunc(d))
			if asJSON {
				return writeHarnessJSON(cmd.OutOrStdout(), reg, rows)
			}
			writeHarnessTable(cmd.OutOrStdout(), rows)
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "Output in JSON format")
	return c
}

type harnessListOutput struct {
	SchemaVersion int                   `json:"schema_version"`
	Harnesses     []harnessregistry.Row `json:"harnesses"`
}

func writeHarnessJSON(w io.Writer, reg *harnessregistry.Registry, rows []harnessregistry.Row) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(harnessListOutput{SchemaVersion: reg.SchemaVersion, Harnesses: rows})
}

func writeHarnessTable(w io.Writer, rows []harnessregistry.Row) {
	tw := tabwriter.NewWriter(w, 0, 0, 3, ' ', 0)
	fmt.Fprintln(tw, "ID\tINSTALLED\tVERSION\tTESTED_VERSIONS\tSTATUS\tWIRE\tAUTH\tGATEWAY\tVERIFY")
	for _, r := range rows {
		version := r.InstalledVersion
		if version == "" {
			version = "-"
		}
		tested := strings.Join(r.TestedVersions, ",")
		if tested == "" {
			tested = "-"
		}
		fmt.Fprintf(tw, "%s\t%v\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.ID, r.Installed, version, tested, r.VersionStatus, r.Wire, r.Auth, r.Gateway, verifyCell(r))
	}
	tw.Flush()
	for _, r := range rows {
		if r.Note != "" {
			fmt.Fprintf(w, "note: %s: %s\n", r.ID, r.Note)
		}
	}
}

func verifyCell(r harnessregistry.Row) string {
	if r.VerifyCount == 0 {
		return "verified"
	}
	return fmt.Sprintf("VERIFY (%d)", r.VerifyCount)
}

func init() {
	rootCmd.AddCommand(newHarnessCommand())
}
