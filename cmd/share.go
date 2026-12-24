// cmd/share.go
package cmd

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nodeshare"
	"github.com/aceteam-ai/citadel-cli/internal/tui/controlcenter"
	"github.com/spf13/cobra"
)

const (
	sharingGrantsCopy  = "Sharing grants job pinning, status, and read surfaces on this node."
	sharingNoShellCopy = "It does not grant shell or desktop control: those still need a separate per-node grant approved on the node."
)

var shareCmd = &cobra.Command{
	Use:   "share",
	Short: "List or change the organizations this node is shared with",
	Long: `List the organizations this node is shared with, or add/remove one.

A node is owned by one organization. The owner organization can share it with
other organizations the signed-in user belongs to. The platform applies its
existing rules unchanged: the caller must be an owner or admin of the owning
organization, only organizations the user belongs to can be selected, the
change is audited, and mesh ACLs are regenerated.

` + sharingGrantsCopy + `
` + sharingNoShellCopy + `

This command uses the node's mesh identity and your signed-in user credential
(ACETEAM_API_KEY or aceteam_api_key). A device token cannot act here.`,
	Example: `  # Show the owner organization and the shared-with list
  citadel share

  # Share this node with a work organization (uuid)
  citadel share add 0d2f8a3e-6f4b-4f4f-9f0e-2b7c1d9a8e11

  # Stop sharing with that organization
  citadel share remove 0d2f8a3e-6f4b-4f4f-9f0e-2b7c1d9a8e11`,
	Run: func(cmd *cobra.Command, args []string) {
		os.Exit(runShareList(cmd.Context()))
	},
}

var shareAddCmd = &cobra.Command{
	Use:   "add <org-uuid>",
	Short: "Share this node with another organization",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		os.Exit(runShareChange(cmd.Context(), args[0], true))
	},
}

var shareRemoveCmd = &cobra.Command{
	Use:   "remove <org-uuid>",
	Short: "Stop sharing this node with another organization",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		os.Exit(runShareChange(cmd.Context(), args[0], false))
	},
}

func init() {
	rootCmd.AddCommand(shareCmd)
	shareCmd.AddCommand(shareAddCmd)
	shareCmd.AddCommand(shareRemoveCmd)
}

// sharingUserCredential resolves the signed-in user credential. A device API
// token is deliberately excluded: sharing acts as the user, not the node's
// device identity.
func sharingUserCredential() (string, error) {
	return sharingUserCredentialFrom(os.Getenv("ACETEAM_API_KEY"), getDeviceConfigFromFile())
}

func sharingUserCredentialFrom(envKey string, dc *DeviceConfig) (string, error) {
	if key := strings.TrimSpace(envKey); key != "" {
		return key, nil
	}
	if dc != nil {
		if key := strings.TrimSpace(dc.AceteamAPIKey); key != "" {
			return key, nil
		}
	}
	return "", fmt.Errorf("%s", nodeshare.ErrNoUserCredential)
}

func sharingAPIBaseURL() string {
	return sharingAPIBaseURLFrom(getDeviceConfigFromFile())
}

func sharingAPIBaseURLFrom(dc *DeviceConfig) string {
	if dc != nil && strings.TrimSpace(dc.APIBaseURL) != "" {
		return strings.TrimSpace(dc.APIBaseURL)
	}
	return authServiceURL
}

// sharingOwnerDisplay names the owner organization from local enrollment
// state. The sharing route has no owner-name field, so the name comes from the
// device config written at enrollment.
func sharingOwnerDisplay(dc *DeviceConfig) string {
	if dc != nil {
		if dc.OrgName != "" && dc.OrgID != "" {
			return fmt.Sprintf("%s (%s)", dc.OrgName, dc.OrgID)
		}
		if dc.OrgName != "" {
			return dc.OrgName
		}
		if dc.OrgID != "" {
			return dc.OrgID
		}
	}
	return "unknown"
}

// resolveSharingNodeID resolves the mesh (Headscale) node id that the sharing
// route keys on -- the same value the heartbeat sends as HeadscaleNodeID.
// It prefers the live mesh status, then a bounded reconnect (the same path
// `citadel status` uses for mesh identity), then the durable identity record
// written by the worker. It never uses a hostname or node name.
func resolveSharingNodeID(ctx context.Context) string {
	reconnect := func(ctx context.Context) bool {
		ok, _ := network.VerifyOrReconnect(ctx)
		return ok
	}
	persisted := func() string {
		rec, err := network.LoadConnectedIdentity()
		if err != nil {
			return ""
		}
		return rec.HeadscaleNodeID
	}
	return resolveSharingNodeIDWith(ctx, network.GetGlobalNodeID, reconnect, persisted)
}

func resolveSharingNodeIDWith(
	ctx context.Context,
	live func(context.Context) string,
	reconnect func(context.Context) bool,
	persisted func() string,
) string {
	if id := strings.TrimSpace(live(ctx)); id != "" {
		return id
	}
	reconnectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if reconnect(reconnectCtx) {
		if id := strings.TrimSpace(live(reconnectCtx)); id != "" {
			return id
		}
	}
	if persisted != nil {
		return strings.TrimSpace(persisted())
	}
	return ""
}

// newSharingService builds the one helper the CLI, TUI and enrollment use.
// The node id is explicit; DeviceConfig.FabricNodeID is not consulted.
func newSharingService(baseURL, credential, nodeID string) *nodeshare.Service {
	return nodeshare.NewService(nodeshare.NewClient(baseURL, credential), nodeID)
}

// sharingService loads the credential and node id, then returns the shared
// helper. Both checks happen before any network request.
func sharingService(ctx context.Context) (*nodeshare.Service, error) {
	credential, err := sharingUserCredential()
	if err != nil {
		return nil, err
	}
	nodeID := resolveSharingNodeID(ctx)
	if nodeID == "" {
		return nil, fmt.Errorf("cannot resolve this node's mesh id; run 'citadel status' while the node is connected, or start the worker once")
	}
	return newSharingService(sharingAPIBaseURL(), credential, nodeID), nil
}

// sharingInfoForUI projects the real GET response into what the node view
// renders: owner name from local enrollment state, shared names from the same
// response.
func sharingInfoForUI(sharing *nodeshare.Sharing) *controlcenter.SharingInfo {
	if sharing == nil {
		return nil
	}
	info := &controlcenter.SharingInfo{Owner: sharingOwnerDisplay(getDeviceConfigFromFile())}
	for _, id := range sharing.SharedWithOrgIDs {
		org := controlcenter.SharingOrg{ID: id}
		for _, named := range sharing.SharedWithOrgs {
			if nodeshare.SameOrgID(named.ID, id) {
				org.Name = named.Name
				break
			}
		}
		info.Orgs = append(info.Orgs, org)
	}
	return info
}

// additionalSharingCandidates returns the organizations a user could also
// share with: every organization except the node's owner organization.
func additionalSharingCandidates(orgs []nodeshare.Organization, ownerOrgID string) []nodeshare.Organization {
	out := make([]nodeshare.Organization, 0, len(orgs))
	for _, org := range orgs {
		if nodeshare.SameOrgID(org.ID, ownerOrgID) {
			continue
		}
		out = append(out, org)
	}
	return out
}

// orgDisplayName prints a server-supplied organization name with control
// bytes stripped, so another organization's name cannot drive the terminal.
func orgDisplayName(org nodeshare.Organization) string {
	if name := nodeshare.SafeText(org.Name); name != "" {
		return name
	}
	return nodeshare.SafeText(org.ID)
}

// parseSharingChoice converts a 1-based menu answer to a candidate index.
// Empty input, out-of-range answers and non-numbers all mean "skip".
func parseSharingChoice(input string, count int) int {
	n, err := strconv.Atoi(strings.TrimSpace(input))
	if err != nil || n < 1 || n > count {
		return -1
	}
	return n - 1
}

func sharingIsInteractive() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// offerSharingAfterEnrollment is a one-time post-enrollment prompt. It checks
// the signed-in user credential before resolving the node id and returns
// silently when the user belongs to only one organization, when the org list
// cannot be read with this credential, or when stdin is not a terminal.
func offerSharingAfterEnrollment(ctx context.Context, nodeID func(context.Context) string, ownerOrgID string) {
	credential, err := sharingUserCredential()
	if err != nil {
		// One dim hint, not a warning: enrollment itself succeeded.
		fmt.Fprintln(os.Stderr, "Tip: set ACETEAM_API_KEY (or aceteam_api_key) to share this node with another organization.")
		return
	}
	if !sharingIsInteractive() {
		return
	}
	id := nodeID(ctx)
	if id == "" {
		return
	}

	client := nodeshare.NewClient(sharingAPIBaseURL(), credential)
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	orgs, err := client.ListOrganizations(listCtx)
	cancel()
	if err != nil {
		return // Cannot offer a choice without the user's organization list.
	}
	candidates := additionalSharingCandidates(orgs, ownerOrgID)
	if len(candidates) == 0 {
		return
	}

	fmt.Println("\nAlso share this node with another organization?")
	for i, org := range candidates {
		fmt.Printf("  %d. %s\n", i+1, orgDisplayName(org))
	}
	fmt.Print("Enter a number to share, or press Enter to skip: ")

	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return
	}
	choice := parseSharingChoice(line, len(candidates))
	if choice < 0 {
		return
	}
	org := candidates[choice]
	changeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	sharing, err := newSharingService(sharingAPIBaseURL(), credential, id).Add(changeCtx, org.ID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Sharing was not changed: %v\n", err)
		return
	}
	if names := nodeshare.OrgNames(sharing); len(names) > 0 {
		fmt.Printf("Shared with: %s\n", strings.Join(names, ", "))
	}
}

func printSharingCredentialHint() {
	fmt.Fprintln(os.Stderr, "Set ACETEAM_API_KEY (or aceteam_api_key in config.yaml) to a signed-in user key.")
}

func printSharingError(err error) {
	if nodeshare.IsNotFound(err) {
		fmt.Fprintln(os.Stderr, "Error: "+nodeshare.NotFoundMessage(err))
		return
	}
	if nodeshare.IsHPCNotShareable(err) {
		fmt.Fprintln(os.Stderr, "Error: "+err.Error())
		return
	}
	fmt.Fprintln(os.Stderr, "Error: "+err.Error())
}

func printSharingState(sharing *nodeshare.Sharing, owner string) {
	fmt.Printf("Owner: %s\n", owner)
	names := nodeshare.OrgNames(sharing)
	if len(names) == 0 {
		fmt.Println("Shared with: none")
	} else {
		fmt.Printf("Shared with: %s\n", strings.Join(names, ", "))
	}
	fmt.Println()
	fmt.Println(sharingGrantsCopy)
	fmt.Println(sharingNoShellCopy)
}

func runShareList(ctx context.Context) int {
	credential, err := sharingUserCredential()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error: "+err.Error())
		printSharingCredentialHint()
		return 1
	}
	nodeID := resolveSharingNodeID(ctx)
	if nodeID == "" {
		fmt.Fprintln(os.Stderr, "Error: cannot resolve this node's mesh id; run 'citadel status' while the node is connected, or start the worker once")
		return 1
	}
	svc := newSharingService(sharingAPIBaseURL(), credential, nodeID)
	listCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	sharing, err := svc.List(listCtx)
	if err != nil {
		printSharingError(err)
		return 1
	}
	printSharingState(sharing, sharingOwnerDisplay(getDeviceConfigFromFile()))
	return 0
}

func runShareChange(ctx context.Context, orgID string, add bool) int {
	if err := nodeshare.ValidateOrgID(orgID); err != nil {
		fmt.Fprintln(os.Stderr, "Error: "+err.Error())
		return 1
	}
	credential, err := sharingUserCredential()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Error: "+err.Error())
		printSharingCredentialHint()
		return 1
	}
	nodeID := resolveSharingNodeID(ctx)
	if nodeID == "" {
		fmt.Fprintln(os.Stderr, "Error: cannot resolve this node's mesh id; run 'citadel status' while the node is connected, or start the worker once")
		return 1
	}

	svc := newSharingService(sharingAPIBaseURL(), credential, nodeID)
	changeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var sharing *nodeshare.Sharing
	if add {
		sharing, err = svc.Add(changeCtx, orgID)
	} else {
		sharing, err = svc.Remove(changeCtx, orgID)
	}
	if err != nil {
		printSharingError(err)
		return 1
	}
	printSharingState(sharing, sharingOwnerDisplay(getDeviceConfigFromFile()))
	return 0
}

// printStatusSharing is the explicit `citadel status --sharing` path. The
// default status run never calls it: a short status invocation must not make a
// network request for sharing each time.
func printStatusSharing(w interface{ Write([]byte) (int, error) }) {
	credential, err := sharingUserCredential()
	if err != nil {
		fmt.Fprintf(w, "  %s\t%s\n", labelColor.Sprint("Owner:"), sharingOwnerDisplay(getDeviceConfigFromFile()))
		fmt.Fprintf(w, "  %s\t%s\n", labelColor.Sprint("Shared with:"), faintColor.Sprint("unavailable (no signed-in user credential)"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	nodeID := resolveSharingNodeID(ctx)
	if nodeID == "" {
		fmt.Fprintf(w, "  %s\t%s\n", labelColor.Sprint("Owner:"), sharingOwnerDisplay(getDeviceConfigFromFile()))
		fmt.Fprintf(w, "  %s\t%s\n", labelColor.Sprint("Shared with:"), faintColor.Sprint("unavailable (mesh id unresolved)"))
		return
	}
	sharing, err := newSharingService(sharingAPIBaseURL(), credential, nodeID).List(ctx)
	fmt.Fprintf(w, "  %s\t%s\n", labelColor.Sprint("Owner:"), sharingOwnerDisplay(getDeviceConfigFromFile()))
	if err != nil {
		fmt.Fprintf(w, "  %s\t%s\n", labelColor.Sprint("Shared with:"), warnColor.Sprint(sharingDisplayError(err)))
		return
	}
	names := nodeshare.OrgNames(sharing)
	if len(names) == 0 {
		fmt.Fprintf(w, "  %s\t%s\n", labelColor.Sprint("Shared with:"), faintColor.Sprint("none"))
		return
	}
	fmt.Fprintf(w, "  %s\t%s\n", labelColor.Sprint("Shared with:"), strings.Join(names, ", "))
}

func sharingDisplayError(err error) string {
	if nodeshare.IsNotFound(err) {
		return nodeshare.NotFoundMessage(err)
	}
	return err.Error()
}
