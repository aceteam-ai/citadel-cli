// cmd/notify.go
// Send a notification from this Citadel node to the account owner.
//
// The node authenticates with its device API token. The backend selects the
// recipient and delivers through the requested channel.
package cmd

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/notify"
	"github.com/spf13/cobra"
)

var (
	notifyTitle          string
	notifyBody           string
	notifyTarget         string
	notifyConversationID string
	notifyChannel        string
	notifySeverity       string
)

var notifyCmd = &cobra.Command{
	Use:   "notify",
	Short: "Send a push or Telegram notification to the account owner",
	Long: `Send a push or Telegram notification from this node through the backend.

The node authenticates with its device API token. The backend derives the
recipient from that token. No recipient or Telegram chat ID is needed.
Push is the default channel and info is the default severity. Omit
--channel or --severity to use the default; an explicitly empty value is
refused so an unset script variable does not silently downgrade a message.

Requires a device API token (stored during 'citadel login' or 'citadel init').

The command returns a nonzero status if the backend refuses the notification.`,
	Example: `  # Notify the org that an agent needs attention, deep-linking to a chat
  citadel notify --title "Approval needed" \
    --body "Agent on this machine wants to deploy" \
    --target chat --conversation 123e4567-e89b-12d3-a456-426614174000

  # Minimal notification
  citadel notify -t "Heads up" -b "Long-running job finished"

  # Send a critical Telegram notification
  citadel notify -t "Action needed" -b "Check the node" --channel telegram --severity critical`,
	Run: func(cmd *cobra.Command, args []string) {
		os.Exit(runNotify(cmd))
	},
}

// notifyDeviceConfigFn is the device-config read runNotify uses; tests swap it
// so they never read the real node config.
var notifyDeviceConfigFn = getDeviceConfigFromFile

// runNotify loads device auth, sends the notification, and returns a process
// exit code (0 = accepted by backend, 1 = error).
func runNotify(cmd *cobra.Command) int {
	stdout, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	request, err := notifyRequestFromFlags(cmd)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	deviceConfig := notifyDeviceConfigFn()
	if deviceConfig == nil || deviceConfig.DeviceAPIToken == "" {
		fmt.Fprintln(stderr, "Error: No device API token found.")
		fmt.Fprintln(stderr, "Run 'citadel login' or 'citadel init' to authenticate first.")
		return 1
	}

	apiBaseURL := deviceConfig.APIBaseURL
	if apiBaseURL == "" {
		apiBaseURL = authServiceURL
	}

	client := notify.NewClient(notify.Config{
		BaseURL: apiBaseURL,
		Token:   deviceConfig.DeviceAPIToken,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	res, err := client.Send(ctx, request)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	if request.Channel == notify.ChannelTelegram {
		fmt.Fprintf(stdout, "Telegram notification handed off by backend (HTTP %d).\n", res.StatusCode)
		return 0
	}

	// A 2xx means the backend accepted the push request. The node cannot
	// observe whether a phone displayed it.
	fmt.Fprintf(stdout, "Notification accepted by backend (HTTP %d).\n", res.StatusCode)
	fmt.Fprintln(stdout, "Delivery to the phone depends on Apple APNs enrollment clearing on the backend.")
	return 0
}

// notifyRequestFromFlags validates the delivery options before sending anything.
// An omitted flag preserves the backend's push and info defaults.
//
// An explicitly empty value (--channel "" or --severity "") is refused on
// purpose rather than treated as unset: it almost always comes from an unset
// shell variable in a script, and silently falling back to push or info would
// hide that mistake, for example by sending a critical alert as info.
func notifyRequestFromFlags(cmd *cobra.Command) (notify.Notification, error) {
	channel := notify.Channel(notifyChannel)
	if cmd.Flags().Changed("channel") && !channel.Valid() {
		return notify.Notification{}, fmt.Errorf("--channel must be push or telegram")
	}
	severity := notify.Severity(notifySeverity)
	if cmd.Flags().Changed("severity") && !severity.Valid() {
		return notify.Notification{}, fmt.Errorf("--severity must be info, warning, or critical")
	}
	return notify.Notification{
		Title: notifyTitle, Body: notifyBody, Target: notify.Target(notifyTarget),
		ConversationID: notifyConversationID, Channel: channel, Severity: severity,
	}, nil
}

func init() {
	rootCmd.AddCommand(notifyCmd)
	notifyCmd.Flags().StringVarP(&notifyTitle, "title", "t", "", "Notification title (required)")
	notifyCmd.Flags().StringVarP(&notifyBody, "body", "b", "", "Notification body (required)")
	notifyCmd.Flags().StringVar(&notifyTarget, "target", "chat", "Deep-link surface: chat|nodes|terminal|settings")
	notifyCmd.Flags().StringVar(&notifyConversationID, "conversation", "", "Conversation ID to deep-link into (optional)")
	notifyCmd.Flags().StringVar(&notifyChannel, "channel", "", "Delivery channel: push|telegram (default push)")
	notifyCmd.Flags().StringVar(&notifySeverity, "severity", "", "Severity: info|warning|critical (default info)")
	_ = notifyCmd.MarkFlagRequired("title")
	_ = notifyCmd.MarkFlagRequired("body")
}
