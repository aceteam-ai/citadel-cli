// cmd/mesh_status.go
// `citadel mesh status` (citadel-cli#2212, slice 1): this node's tunnel and
// per-peer paths in a fixed JSON schema the desktop app reads, so it needs no
// general shell to show the mesh.
package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/spf13/cobra"
)

var meshStatusJSON bool

// meshStatusTimeout bounds the reconnect and status read.
const meshStatusTimeout = 10 * time.Second

var meshStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show this node's mesh tunnel and peers (direct or relay, handshake, traffic)",
	Long: `Show this node's AceTeam Network tunnel and its peers: whether each peer
is reached directly or through a relay, the last handshake, and traffic
counters. The control-plane state is the running worker's.

With --json the output has a fixed schema (schema_version) for tools such as
the desktop app. Traffic counters are cumulative; take two readings for a rate.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		report := collectMeshStatus(context.Background(), meshStatusDeps{
			hasState:  network.HasState,
			reconnect: network.VerifyOrReconnect,
			status:    network.GetGlobalMeshStatus,
			marker:    func() *network.MeshSessionMarker { return network.LoadMeshSessionMarker(network.GetNodeConfigDir()) },
			now:       time.Now,
		})
		return writeMeshStatus(cmd.OutOrStdout(), report, meshStatusJSON)
	},
}

// meshStatusDeps are the edges collectMeshStatus reaches; tests fake them.
type meshStatusDeps struct {
	hasState  func() bool
	reconnect func(context.Context) (bool, error)
	status    func(context.Context, *network.MeshSessionMarker, time.Time) (network.MeshStatusReport, error)
	marker    func() *network.MeshSessionMarker
	now       func() time.Time
}

// collectMeshStatus always returns a report. A node that is not logged in, not
// connected, or whose status cannot be read reports a down tunnel with a
// closed-set detail; error text is never copied into the report.
func collectMeshStatus(ctx context.Context, d meshStatusDeps) network.MeshStatusReport {
	marker := d.marker()
	now := d.now()
	down := func(detail string) network.MeshStatusReport {
		r := network.NewMeshStatusReport(marker, now)
		r.Tunnel.Detail = detail
		return r
	}
	if !d.hasState() {
		return down(network.MeshTunnelDetailNotLoggedIn)
	}
	ctx, cancel := context.WithTimeout(ctx, meshStatusTimeout)
	defer cancel()
	if ok, _ := d.reconnect(ctx); !ok {
		return down(network.MeshTunnelDetailNotConnected)
	}
	r, err := d.status(ctx, marker, now)
	if err != nil {
		return down(network.MeshTunnelDetailUnavailable)
	}
	return r
}

func writeMeshStatus(w io.Writer, r network.MeshStatusReport, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	state := "down"
	if r.Tunnel.Up {
		state = "up"
	}
	if r.Tunnel.Detail != "" {
		state += " (" + r.Tunnel.Detail + ")"
	}
	fmt.Fprintf(tw, "Tunnel:\t%s\n", state)
	cp := r.Tunnel.ControlPlane
	if r.Tunnel.LastMapUpdateAgeSeconds != nil {
		cp += fmt.Sprintf(" (last map update %ds ago)", *r.Tunnel.LastMapUpdateAgeSeconds)
	}
	fmt.Fprintf(tw, "Control plane:\t%s\n", cp)
	if len(r.Tunnel.IPs) > 0 {
		fmt.Fprintf(tw, "Mesh IPs:\t%s\n", strings.Join(r.Tunnel.IPs, ", "))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if len(r.Peers) == 0 {
		_, err := fmt.Fprintln(w, "\nNo peers.")
		return err
	}
	fmt.Fprintln(w)
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "PEER\tIP\tONLINE\tPATH\tHANDSHAKE\tRX\tTX")
	for _, p := range r.Peers {
		path := p.Path
		switch {
		case p.Endpoint != "":
			path += " " + p.Endpoint
		case p.RelayRegion != "":
			path += " " + p.RelayRegion
		}
		hs := p.LastHandshakeAt
		if hs == "" {
			hs = "-"
		}
		online := "no"
		if p.Online {
			online = "yes"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%d\n", p.Name, firstOrDash(p.IPs), online, path, hs, p.RxBytes, p.TxBytes)
	}
	return tw.Flush()
}

func firstOrDash(s []string) string {
	if len(s) == 0 {
		return "-"
	}
	return s[0]
}

func init() {
	meshCmd.AddCommand(meshStatusCmd)
	meshStatusCmd.Flags().BoolVar(&meshStatusJSON, "json", false, "Output in a fixed JSON schema")
}
