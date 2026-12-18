package cmd

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/spf13/cobra"
)

// newPermissionStreamsCommand edits the node-local Streams permission and its
// allowlist. These are local writers only: no job, page or MCP tool reaches
// them, so a stream definition can never widen what the node reads.
func newPermissionStreamsCommand(dir func() string) *cobra.Command {
	return &cobra.Command{
		Use:   "streams <enable|disable|status|allow-path PATH|remove-path PATH|allow-bind ADDR|remove-bind ADDR|allow-source CIDR|remove-source CIDR>",
		Short: "Allow stream sources on this node (default off)",
		Long: `Control the always-on stream host (citadel stream serve).

Streams is off by default. While it is off the worker never starts the stream
host, and a running host stops within one permission check.

A file source may only read a path in the allowlist. An entry ending in "/"
allows every file under that directory. Syslog listeners bind to loopback
unless their address is allowed with allow-bind; a listener on any other
address accepts only senders inside an allow-source prefix.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			action := strings.ToLower(strings.TrimSpace(args[0]))
			out := cmd.OutOrStdout()
			switch action {
			case "enable", "disable":
				if len(args) != 1 {
					return fmt.Errorf("streams %s takes no value", action)
				}
				enabled := action == "enable"
				if err := setStreamsPermission(dir(), enabled); err != nil {
					return err
				}
				fmt.Fprintf(out, "Streams %s.\n", enabledLabel(enabled))
				return nil
			case "status":
				return printStreamsPermission(cmd, dir())
			}
			if len(args) != 2 {
				return fmt.Errorf("streams %s needs a value", action)
			}
			if err := editStreamSettings(dir(), action, strings.TrimSpace(args[1])); err != nil {
				return err
			}
			fmt.Fprintf(out, "Stream allowlist updated (%s).\n", action)
			return printStreamsPermission(cmd, dir())
		},
	}
}

func setStreamsPermission(dir string, enabled bool) error {
	p, err := config.LoadPermissionsStrict(dir)
	if err != nil {
		return errors.New("node permission settings are unreadable; no changes saved")
	}
	if config.SetupPostureActive(dir) && enabled {
		return errors.New("this PC is in the co-browse-only setup posture; streams cannot be enabled")
	}
	p.Streams = enabled
	if err := config.SavePermissions(dir, p); err != nil {
		return errors.New("could not save the Streams setting")
	}
	log.Printf("[permission] audit streams=%s actor=local via=cli", onOff(enabled))
	return nil
}

func editStreamSettings(dir, action, value string) error {
	s, err := config.LoadStreamSettingsStrict(dir)
	if err != nil {
		return fmt.Errorf("stream settings are unreadable; no changes saved: %w", err)
	}
	var list *[]string
	switch action {
	case "allow-path", "remove-path":
		list = &s.AllowedPaths
		if !config.ValidStreamPathEntry(value) {
			return errors.New("a stream path must be absolute and clean; end it with / to allow a directory")
		}
	case "allow-bind", "remove-bind":
		list = &s.SyslogBinds
	case "allow-source", "remove-source":
		list = &s.SyslogSources
	default:
		return fmt.Errorf("unknown streams action %q", action)
	}
	if strings.HasPrefix(action, "allow-") {
		if !slices.Contains(*list, value) {
			*list = append(*list, value)
		}
	} else {
		*list = slices.DeleteFunc(*list, func(v string) bool { return v == value })
	}
	if err := config.SaveStreamSettings(dir, s); err != nil {
		return err
	}
	log.Printf("[permission] audit streams_%s actor=local via=cli", strings.ReplaceAll(action, "-", "_"))
	return nil
}

func printStreamsPermission(cmd *cobra.Command, dir string) error {
	p, err := config.LoadPermissionsStrict(dir)
	if err != nil {
		return errors.New("node permission settings are unreadable")
	}
	s, err := config.LoadStreamSettingsStrict(dir)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Streams: %s\n", enabledLabel(p.Streams))
	fmt.Fprintf(out, "Allowed paths: %s\n", listOrNone(s.AllowedPaths))
	fmt.Fprintf(out, "Syslog binds beyond loopback: %s\n", listOrNone(s.SyslogBinds))
	fmt.Fprintf(out, "Syslog sender prefixes: %s\n", listOrNone(s.SyslogSources))
	return nil
}

func listOrNone(v []string) string {
	if len(v) == 0 {
		return "none"
	}
	return strings.Join(v, ", ")
}
