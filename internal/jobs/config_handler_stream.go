package jobs

import "fmt"

// applyDeviceConfigStreamFilter drops the permission-granting fields from an
// APPLY_DEVICE_CONFIG that did not arrive on this node's own per-node stream
// (see IsPerNodeStream), and returns one job-result line per dropped field.
//
// A node passcode set OR clear and enabling Console/Desktop/Files/Shell are
// node-targeted privilege changes. From a shared org pool any agent on the
// account could otherwise grant itself a surface or replace the passcode that
// gates it. Turning a surface OFF is deliberately left alone, so revocation is
// never blocked by the transport. Every other field keeps its behavior.
func applyDeviceConfigStreamFilter(sourceQueue string, config *DeviceConfig) string {
	if IsPerNodeStream(sourceQueue) {
		return ""
	}
	var result string
	drop := func(field, what string) {
		result += fmt.Sprintf("\nDropped %s: %s can only be enabled on this node's own stream", field, what)
	}
	if config.ConsoleEnabled != nil && *config.ConsoleEnabled {
		config.ConsoleEnabled = nil
		drop("consoleEnabled", "Console (terminal) access")
	}
	if config.DesktopEnabled != nil && *config.DesktopEnabled {
		config.DesktopEnabled = nil
		drop("desktopEnabled", "Desktop (screen/VNC) access")
	}
	if config.FilesEnabled != nil && *config.FilesEnabled {
		config.FilesEnabled = nil
		drop("filesEnabled", "Files (browse/host) access")
	}
	if config.ShellEnabled != nil && *config.ShellEnabled {
		config.ShellEnabled = nil
		drop("shellEnabled", "Shell (remote command) access")
	}
	if config.NodePasscode != nil {
		// Includes an empty value (the clear request): both a set and a clear
		// are node-targeted privilege changes.
		config.NodePasscode = nil
		result += "\nDropped nodePasscode: the node passcode can only be set or cleared on this node's own stream"
	}
	return result
}
