package jobs

import "fmt"

// deviceConfigGrant is one APPLY_DEVICE_CONFIG request that turns something
// on. take clears the request from config and reports whether it was a
// turn-on; a turn-off or an absent field is left alone and reports false.
type deviceConfigGrant struct {
	field string // JSON key, named in the job result
	what  string // human label, named in the job result
	take  func(*DeviceConfig) bool
}

// takeOn clears an explicit true and reports whether it did.
func takeOn(p **bool) bool {
	if *p != nil && **p {
		*p = nil
		return true
	}
	return false
}

// deviceConfigGrants is the single list of turn-on requests that neither a
// shared queue (applyDeviceConfigStreamFilter) nor a remote sender to a
// setup-page PC (applySetupPostureFilter) may apply. Both filters walk this
// list, so a new grant field added here is refused by both.
var deviceConfigGrants = []deviceConfigGrant{
	{"browserEnabled", "Browser access", func(c *DeviceConfig) bool { return takeOn(&c.BrowserEnabled) }},
	{"consoleEnabled", "Console (terminal) access", func(c *DeviceConfig) bool { return takeOn(&c.ConsoleEnabled) }},
	{"browserEnabled", "Browser (isolated co-browse) access", func(c *DeviceConfig) bool { return takeOn(&c.BrowserEnabled) }},
	{"desktopEnabled", "Desktop (screen/VNC) access", func(c *DeviceConfig) bool { return takeOn(&c.DesktopEnabled) }},
	{"filesEnabled", "Files (browse/host) access", func(c *DeviceConfig) bool { return takeOn(&c.FilesEnabled) }},
	{"shellEnabled", "Shell (remote command) access", func(c *DeviceConfig) bool { return takeOn(&c.ShellEnabled) }},
	{"egressRelay", "the egress relay", func(c *DeviceConfig) bool { return takeOn(&c.EgressRelay) }},
	{"egressAllowLan", "egress relay LAN destinations", func(c *DeviceConfig) bool { return takeOn(&c.EgressAllowLan) }},
	{"vncEnabled", "the VNC server", func(c *DeviceConfig) bool {
		if !c.VNCEnabled {
			return false
		}
		// The password only matters with VNC on; drop it with the grant.
		c.VNCEnabled, c.VNCPassword = false, ""
		return true
	}},
	{"services", "services", func(c *DeviceConfig) bool {
		// A listed service is added to the manifest, which a worker start
		// brings up, so the list itself is a turn-on even without autoStart.
		if len(c.Services) == 0 && !c.AutoStartServices {
			return false
		}
		c.Services, c.AutoStartServices = nil, false
		return true
	}},
}

// applyDeviceConfigStreamFilter drops the permission-granting fields from an
// APPLY_DEVICE_CONFIG that did not arrive on this node's own per-node stream
// (see IsPerNodeStream), and returns one job-result line per dropped field.
//
// A node passcode set OR clear and every turn-on in deviceConfigGrants
// (Console, Desktop, Files, Shell, the egress relay and its LAN destinations,
// the VNC server and its password, services) are node-targeted privilege
// changes. From a shared org pool any agent on the account could otherwise
// grant itself a surface or replace the passcode that gates it. Turning
// something OFF is deliberately left alone, so revocation is never blocked by
// the transport. Every other field keeps its behavior.
func applyDeviceConfigStreamFilter(sourceQueue string, config *DeviceConfig) string {
	if IsPerNodeStream(sourceQueue) {
		return ""
	}
	var result string
	for _, g := range deviceConfigGrants {
		if g.take(config) {
			result += fmt.Sprintf("\nDropped %s: %s can only be enabled on this node's own stream", g.field, g.what)
		}
	}
	if config.NodePasscode != nil {
		// Includes an empty value (the clear request): both a set and a clear
		// are node-targeted privilege changes.
		config.NodePasscode = nil
		result += "\nDropped nodePasscode: the node passcode can only be set or cleared on this node's own stream"
	}
	return result
}
