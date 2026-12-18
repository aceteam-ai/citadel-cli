package cmd

import (
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/notify"
)

func TestNotifyFlagParsing(t *testing.T) {
	// The registered command owns these flags. Reset its global flag state after
	// each case so another command test cannot inherit a delivery selection.
	flags := notifyCmd.Flags()
	channelFlag := flags.Lookup("channel")
	severityFlag := flags.Lookup("severity")
	if channelFlag == nil || severityFlag == nil {
		t.Fatal("notify delivery flags are not registered")
	}
	t.Cleanup(func() {
		notifyTitle, notifyBody, notifyConversationID = "", "", ""
		notifyTarget, notifyChannel, notifySeverity = "chat", "", ""
		channelFlag.Changed, severityFlag.Changed = false, false
	})

	cases := []struct {
		name, channel, severity string
		args                    []string
		wantError               string
	}{
		{name: "defaults", args: []string{"--title", "Heads up", "--body", "Job finished"}},
		{name: "telegram critical", args: []string{"--title", "Action", "--body", "Review", "--channel", "telegram", "--severity", "critical"}, channel: "telegram", severity: "critical"},
		{name: "push info", args: []string{"--title", "Notice", "--body", "Ready", "--channel", "push", "--severity", "info"}, channel: "push", severity: "info"},
		{name: "push warning", args: []string{"--title", "Warning", "--body", "Review", "--channel", "push", "--severity", "warning"}, channel: "push", severity: "warning"},
		{name: "invalid channel", args: []string{"--title", "a", "--body", "b", "--channel", "email"}, wantError: "--channel must be push or telegram"},
		{name: "empty channel", args: []string{"--title", "a", "--body", "b", "--channel", ""}, wantError: "--channel must be push or telegram"},
		{name: "invalid severity", args: []string{"--title", "a", "--body", "b", "--severity", "urgent"}, wantError: "--severity must be info, warning, or critical"},
		{name: "empty severity", args: []string{"--title", "a", "--body", "b", "--severity", ""}, wantError: "--severity must be info, warning, or critical"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notifyTitle, notifyBody, notifyConversationID = "", "", ""
			notifyTarget, notifyChannel, notifySeverity = "chat", "", ""
			channelFlag.Changed, severityFlag.Changed = false, false
			if err := notifyCmd.ParseFlags(tc.args); err != nil {
				t.Fatalf("parse registered flags: %v", err)
			}
			got, err := notifyRequestFromFlags(notifyCmd)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("notifyRequestFromFlags: %v", err)
			}
			if got.Channel != notify.Channel(tc.channel) || got.Severity != notify.Severity(tc.severity) {
				t.Fatalf("channel and severity = %q, %q; want %q, %q", got.Channel, got.Severity, tc.channel, tc.severity)
			}
			if got.Title == "" || got.Body == "" {
				t.Fatalf("registered title/body flags were not parsed: %+v", got)
			}
		})
	}
}
