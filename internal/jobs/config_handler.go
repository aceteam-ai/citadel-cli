// Package jobs provides job handlers for the Citadel worker.
//
// This file implements the APPLY_DEVICE_CONFIG job handler which applies
// device configuration received from the Python worker after device authorization.
package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/clilog"
	"github.com/aceteam-ai/citadel-cli/internal/compose"
	citadelconfig "github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/services"
	"gopkg.in/yaml.v3"
)

// enabledLabel renders a human-readable enabled/disabled label for result lines.
func enabledLabel(enabled bool) string {
	if enabled {
		return "enabled"
	}
	return "disabled"
}

// applyNVRConfig applies the NVRSelfHeal/NVRStallSeconds device-config pointers
// (citadel-cli#1299) to the persisted nvr.yaml at nvrConfigDir, load-modify-save
// (only the fields the platform actually set are touched; the other field's
// persisted value survives untouched). A non-positive NVRStallSeconds clears
// the dwell override, restoring the built-in default. Returns a message suffix
// describing what happened (possibly "").
//
// nvrConfigDir is an explicit parameter -- not resolved internally via
// network.GetNodeConfigDir() -- for the same hermetic-testing reason as
// applyEgressRelayConfig. The production call site passes the
// machine-convergent node config dir, the one a systemd-root `citadel work` and
// an interactive operator both read, rather than invoker-scoped
// platform.ConfigDir().
func applyNVRConfig(nvrConfigDir string, config *DeviceConfig) string {
	if config.NVRSelfHeal == nil && config.NVRStallSeconds == nil {
		return ""
	}

	n := citadelconfig.LoadNVR(nvrConfigDir)
	if config.NVRSelfHeal != nil {
		n.SelfHealEnabled = *config.NVRSelfHeal
	}
	if config.NVRStallSeconds != nil {
		if *config.NVRStallSeconds > 0 {
			n.StallSeconds = *config.NVRStallSeconds
		} else {
			n.StallSeconds = 0
		}
	}

	if err := citadelconfig.SaveNVR(nvrConfigDir, n); err != nil {
		return fmt.Sprintf("\nWarning: failed to persist nvr config: %v", err)
	}

	var result string
	if config.NVRSelfHeal != nil {
		result += fmt.Sprintf("\nNVR self-heal %s (takes effect on next worker start)", enabledLabel(*config.NVRSelfHeal))
	}
	if config.NVRStallSeconds != nil {
		if *config.NVRStallSeconds > 0 {
			result += fmt.Sprintf("\nNVR stall threshold set to %ds (takes effect on next worker start)", *config.NVRStallSeconds)
		} else {
			result += "\nNVR stall threshold reset to the built-in default (takes effect on next worker start)"
		}
	}
	return result
}

// applyEgressRelayConfig applies the EgressRelay/EgressAllowLan device-config
// pointers (citadel #787) to the persisted egress-relay.yaml at
// relayConfigDir, load-modify-save (only the fields the platform actually set
// are touched; the other field's persisted value survives untouched). Returns
// a message suffix describing what happened (possibly "").
//
// relayConfigDir is an explicit parameter -- not resolved internally via
// network.GetNodeConfigDir() -- specifically so this function is a pure,
// hermetically-testable unit: network.GetNodeConfigDir() resolves to a
// MACHINE-GLOBAL path (via /etc/citadel/config.yaml when present) that a
// test's $HOME override cannot redirect, so calling it directly from a test
// risks writing into a real node's actual config directory on a machine that
// happens to run one (exactly the hazard documented at length in this repo's
// CLAUDE.md/worktree memory around --node-dir and GetNodeConfigDir()). The
// ONE production call site (Execute, below) passes network.GetNodeConfigDir()
// -- the machine-convergent directory, NOT platform.ConfigDir() -- because
// this value must read back identically for a systemd-root `citadel work`, an
// interactive `citadel egress-relay status`, and a `citadel mcp` process,
// which is exactly the cross-invocation-context divergence
// platform.ConfigDir() cannot guarantee (see CLAUDE.md's
// ConfigDir()/GetNodeConfigDir() note).
func applyEgressRelayConfig(relayConfigDir string, config *DeviceConfig) string {
	if config.EgressRelay == nil && config.EgressAllowLan == nil {
		return ""
	}

	relay := citadelconfig.LoadEgressRelay(relayConfigDir)
	if config.EgressRelay != nil {
		relay.Enabled = *config.EgressRelay
	}
	if config.EgressAllowLan != nil {
		relay.AllowLAN = *config.EgressAllowLan
	}

	if err := citadelconfig.SaveEgressRelay(relayConfigDir, relay); err != nil {
		return fmt.Sprintf("\nWarning: failed to persist egress relay config: %v", err)
	}

	var result string
	if config.EgressRelay != nil {
		result += fmt.Sprintf("\nEgress relay %s (takes effect on next worker start)", enabledLabel(*config.EgressRelay))
	}
	if config.EgressAllowLan != nil {
		result += fmt.Sprintf("\nEgress relay LAN/mesh destinations %s (takes effect on next worker start)", enabledLabel(*config.EgressAllowLan))
	}
	return result
}

// applyDocumentParseConfig applies the DocumentParse device-config setting
// (citadel-cli#2298) to document-parse.yaml in nodeDir and returns a
// job-result line ("" when the request carried none). The setting replaces the
// whole file: an absent object leaves it untouched, {"default":""} clears the
// node default, and an invalid value (not a document_parse engine, a model the
// engine does not offer) is refused with a warning and leaves the file as it
// was. Like applyEgressRelayConfig, nodeDir is a parameter so the unit stays
// hermetic; Execute passes the machine-convergent node config dir.
func applyDocumentParseConfig(nodeDir string, config *DeviceConfig) string {
	if config.DocumentParse == nil {
		return ""
	}
	setting := citadelconfig.DocumentParse{Default: config.DocumentParse.Default, Model: config.DocumentParse.Model}
	if err := citadelconfig.SaveDocumentParse(nodeDir, &setting); err != nil {
		return fmt.Sprintf("\nWarning: document parse default not changed: %v", err)
	}
	if setting.Default == "" {
		return "\nDocument parse default cleared (a request must name an engine when several are installed)"
	}
	if setting.Model == "" {
		return fmt.Sprintf("\nDocument parse default set to %s", setting.Default)
	}
	return fmt.Sprintf("\nDocument parse default set to %s (model %s)", setting.Default, setting.Model)
}

// applyCobrowsePublicOnly applies a remote cobrowsePublicOnly request to the
// permissions file in permissionsDir and returns the job-result line. Only
// enabling is honored remotely (see DeviceConfig.CobrowsePublicOnly). A
// permissions file that cannot be read or parsed is left as it is: rewriting it
// from defaults would drop the operator's other settings, and an unreadable
// file already makes remote sessions public-only.
func applyCobrowsePublicOnly(permissionsDir string, enable bool) string {
	if !enable {
		return "\nCo-browse public-only egress can only be turned off on this computer ('citadel permission cobrowse-public-only disable'); remote request ignored"
	}
	perms, err := citadelconfig.LoadPermissionsStrict(permissionsDir)
	if err != nil {
		return fmt.Sprintf("\nWarning: co-browse public-only egress not saved, the permissions file could not be read (remote sessions are public-only until it is fixed): %v", err)
	}
	if perms.CobrowsePublicOnly {
		return "\nCo-browse public-only egress already enabled"
	}
	perms.CobrowsePublicOnly = true
	if err := citadelconfig.SavePermissions(permissionsDir, perms); err != nil {
		return fmt.Sprintf("\nWarning: failed to persist co-browse public-only egress: %v", err)
	}
	return "\nCo-browse public-only egress enabled (applies from the next remote session start)"
}

// serviceNamePattern validates service names to prevent path traversal.
// Only allows lowercase alphanumeric characters and hyphens.
var serviceNamePattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// DeviceConfig represents the configuration received from the onboarding wizard.
type DeviceConfig struct {
	DeviceName              string   `json:"deviceName"`
	Services                []string `json:"services"`
	AutoStartServices       bool     `json:"autoStartServices"`
	SSHEnabled              bool     `json:"sshEnabled"`
	CustomTags              []string `json:"customTags"`
	HealthMonitoringEnabled bool     `json:"healthMonitoringEnabled"`
	AlertOnOffline          bool     `json:"alertOnOffline"`
	AlertOnHighTemp         bool     `json:"alertOnHighTemp"`
	VNCEnabled              bool     `json:"vncEnabled"`
	VNCPassword             string   `json:"vncPassword,omitempty"`
	// MeetingEnabled is the programmatic path for the `meeting` capability opt-out
	// (aceteam#5098). It is a pointer so an omitted field (nil) leaves the node's
	// persisted toggle untouched — a plain bool would default to false and silently
	// opt every node out the moment any device config is applied. A non-nil value
	// writes the same meeting.yaml the Control Center toggle and detector use.
	MeetingEnabled *bool `json:"meetingEnabled,omitempty"`
	// AudioBackupEnabled is the programmatic path for the sovereign audio-backup
	// opt-out (aceteam#5097). Pointer for the same reason as MeetingEnabled: nil
	// leaves the persisted value untouched.
	AudioBackupEnabled *bool `json:"audioBackupEnabled,omitempty"`
	// MeetingRetentionDays sets the local-recording retention window
	// (aceteam#5097). Pointer so nil leaves the persisted value untouched; a
	// non-positive value is clamped to the default by the config accessor.
	MeetingRetentionDays *int `json:"meetingRetentionDays,omitempty"`

	// ConsoleEnabled/DesktopEnabled/FilesEnabled are the programmatic opt-IN path
	// for the sensitive remote-access surfaces (aceteam#6524). They are pointers
	// so an omitted field (nil) leaves the node's persisted permission untouched —
	// a plain bool would default to false and silently disable a surface the
	// moment any device config is applied. A non-nil value writes the same
	// permissions.yaml the Control Center toggle and the gateway/listener gates
	// read. These are default-DENY on a fresh node, so the platform must send
	// `true` here (together with a NodePasscode) to actually enable a surface.
	ConsoleEnabled *bool `json:"consoleEnabled,omitempty"`
	DesktopEnabled *bool `json:"desktopEnabled,omitempty"`
	FilesEnabled   *bool `json:"filesEnabled,omitempty"`
	BrowserEnabled *bool `json:"browserEnabled,omitempty"`
	// ExpiresAt supplies per-surface RFC 3339 deadlines for explicit enables.
	// An omitted deadline makes a re-enable permanent. Revocation clears it.
	ExpiresAt map[string]string `json:"expiresAt,omitempty"`

	// ShellEnabled is the programmatic opt-IN for remote shell command execution
	// (SHELL_COMMAND jobs), the surface behind the platform's node-management tabs
	// (logs/services/docker), which run shell commands. Pointer for the same
	// absent(nil)-vs-explicit reason as the other *Enabled flags: an omitted field
	// leaves the node's persisted `shell` permission untouched. Default-DENY on a
	// fresh node (aceteam#6524 / #6149), so the platform must send `true` here
	// (together with a NodePasscode) to enable it. Even enabled, shell stays
	// fail-closed until a passcode is set AND presented per SHELL_COMMAND, exactly
	// like console/desktop/files.
	ShellEnabled         *bool `json:"shellEnabled,omitempty"`
	ContainerHostEnabled *bool `json:"containerHostEnabled,omitempty"`

	// EnergySampling is the programmatic opt-IN for the per-request energy receipt
	// (aceteam#6635). Pointer for the same absent(nil)-vs-explicit reason as the
	// other *Enabled flags: an omitted field leaves the node's persisted energy
	// toggle untouched. A non-nil value writes the same energy.yaml the operator's
	// env var / settings and the footprint sampler read. Default-OFF on a fresh
	// node (it adds an nvidia-smi power probe per tick), so the platform must send
	// `true` here to turn it on.
	EnergySampling *bool `json:"energySampling,omitempty"`

	// EgressRelay is the programmatic opt-IN for the on-node SOCKS5 egress relay
	// (citadel #787). Pointer for the same absent(nil)-vs-explicit reason as the
	// other *Enabled flags: an omitted field leaves the node's persisted
	// egress-relay toggle untouched. A non-nil value writes the same
	// egress-relay.yaml the `citadel egress-relay` CLI and the local MCP tool
	// read/write. Default-OFF on a fresh node, and even when enabled the relay
	// only serves a same-org verified mesh peer (network.WhoIsPeer) — there is no
	// token/passcode fallback for it.
	EgressRelay *bool `json:"egressRelay,omitempty"`
	// EgressAllowLan is the programmatic opt-IN for the egress relay's LAN/mesh
	// pivot destination policy (citadel #787). Pointer for the same reason as
	// EgressRelay: nil leaves the persisted value untouched. Default-OFF (deny
	// RFC1918/loopback/link-local/CGNAT destinations); a non-nil `true` lets an
	// authorized peer CONNECT into this node's own LAN/mesh through the relay.
	EgressAllowLan *bool `json:"egressAllowLan,omitempty"`

	// DocumentParse sets the node's default document-parse engine
	// (citadel-cli#2298): the engine a DOCUMENT_PARSE job that names none is
	// routed to. A pointer so an omitted field leaves the persisted
	// document-parse.yaml untouched; a present object replaces it, and
	// {"default": ""} clears the default. Selecting a parser grants nothing, so
	// a setup-posture PC applies it like any other request.
	DocumentParse *DocumentParseSetting `json:"documentParse,omitempty"`

	// NodePasscode sets (or, when empty, clears) the per-node passcode that gates
	// the sensitive surfaces (aceteam#6524). Pointer so nil leaves the stored
	// passcode untouched; a non-nil value is bcrypt-hashed before it is persisted
	// (the plaintext PIN is never written to disk). Enabling a surface without a
	// passcode leaves it fail-closed, so the platform should set this alongside
	// the *Enabled flags.
	NodePasscode *string `json:"nodePasscode,omitempty"`

	// CobrowsePublicOnly turns on the public-only egress guard for remote
	// co-browse sessions (citadel-cli#1867 C4b). Only `true` is applied: a
	// remote request cannot loosen it, because any agent on the account could
	// otherwise switch the guard off. `false` is reported as ignored; the
	// operator turns it off locally with `citadel permission
	// cobrowse-public-only disable`. Nil leaves the persisted value untouched.
	CobrowsePublicOnly *bool `json:"cobrowsePublicOnly,omitempty"`

	// DefaultServe is the platform-pushed opt-IN for the "default-serve"
	// appliance-mode reconcile (citadel-cli#628): on a truly blank GPU node,
	// `citadel work` startup auto-serves a VRAM-sized model exactly once,
	// ever. Pointer for the same absent(nil)-vs-explicit reason as the other
	// *Enabled flags: an omitted field leaves the node's persisted
	// default-serve toggle untouched. A non-nil value writes the same
	// default-serve.yaml the CITADEL_DEFAULT_SERVE env var / manifest
	// default_serve key are also read alongside (see
	// cmd/default_serve.go's resolveDefaultServe precedence). Default-DENY
	// on a fresh node, so the platform must send `true` here to opt in.
	DefaultServe *bool `json:"defaultServe,omitempty"`

	// NVRSelfHeal is the programmatic kill switch for the nvr module's
	// per-camera self-heal monitor (citadel-cli#1299, follow-up to #1295). The
	// monitor is DEFAULT ON for a node with the NVR module, and until this field
	// existed the only way to turn it off on a fleet node was to edit the
	// managed systemd unit's Environment= and restart. Pointer for the same
	// absent(nil)-vs-explicit reason as the other *Enabled flags: an omitted
	// field leaves the node's persisted nvr.yaml toggle untouched, while a
	// non-nil `false` disables self-heal and `true` restores the default. A
	// non-nil value writes the same nvr.yaml the CITADEL_NVR_SELF_HEAL env var
	// is read alongside (see cmd/nvr_monitor.go's resolveNVRSelfHeal
	// precedence).
	NVRSelfHeal *bool `json:"nvrSelfHeal,omitempty"`
	// NVRStallSeconds tunes the self-heal stall dwell (how long a camera may
	// report zero frames before the first bridge restart) without an env var or
	// unit edit. Pointer so nil leaves the persisted value untouched; a
	// positive value persists, and 0 (or negative) clears the override back to
	// the built-in 5-minute default.
	NVRStallSeconds *int `json:"nvrStallSeconds,omitempty"`
}

// DocumentParseSetting is the wire form of config.DocumentParse.
type DocumentParseSetting struct {
	// Default is the document_parse engine's registry name, or "" to clear.
	Default string `json:"default"`
	// Model optionally selects the default engine's model: "2b" or "500m" for
	// granite-docling.
	Model string `json:"model,omitempty"`
}

// ConfigHandler handles APPLY_DEVICE_CONFIG jobs.
// It implements the jobs.JobHandler interface.
type ConfigHandler struct {
	// gpuCount is an isolated test seam; production uses the bounded tri-state probe.
	gpuCount func() int
	// ConfigDir is the directory where citadel configuration is stored.
	// If empty, defaults to ~/citadel-node
	ConfigDir string
	// PermissionsDir is the authoritative node directory containing
	// permissions.yaml. When empty, the legacy invoker-scoped location is kept
	// for embedders. Production workers always pass their resolved node config
	// directory explicitly.
	PermissionsDir string
	// WorkspaceDir is the absolute node workspace root, exported to compose as
	// CITADEL_WORKSPACE. The worker sets it to the same resolved path
	// ServiceHandler.WorkspaceDir and cmd's resolveWorkspaceDir use, so an
	// APPLY_DEVICE_CONFIG compose-up never depends on a compose file's default.
	WorkspaceDir string
}

// NewConfigHandler creates a new config handler.
func NewConfigHandler(configDir string) *ConfigHandler {
	return &ConfigHandler{
		ConfigDir: configDir,
	}
}

// Execute applies the device configuration.
// It implements the jobs.JobHandler interface.
func (h *ConfigHandler) Execute(ctx JobContext, job *nexus.Job) ([]byte, error) {
	// Parse configuration from payload
	configJSON, ok := job.Payload["config"]
	if !ok {
		return nil, fmt.Errorf("missing 'config' field in job payload")
	}

	var config DeviceConfig
	if err := json.Unmarshal([]byte(configJSON), &config); err != nil {
		return nil, fmt.Errorf("failed to parse config JSON: %w", err)
	}
	deadlines, err := config.permissionDeadlines()
	if err != nil {
		return nil, err
	}
	// Refuse a remote enable before path discovery or any unrelated config effect.
	if config.ContainerHostEnabled != nil && *config.ContainerHostEnabled {
		return nil, fmt.Errorf("container hosting can only be enabled locally by the node owner")
	}

	// Determine config directory
	//
	// Production workers pass their already-resolved node directory explicitly
	// through LegacyHandlerOpts. The $HOME fallback remains only for legacy
	// embedders that construct ConfigHandler directly with an empty path; new
	// worker entry points must always pass the resolved directory.
	configDir := h.ConfigDir
	if configDir == "" {
		homeDir, err := platform.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("failed to get home directory: %w", err)
		}
		configDir = filepath.Join(homeDir, "citadel-node")
	}

	// A PC connected from its setup page keeps its own permissions
	// (citadel-cli#1867 C5): drop every request that would turn something on
	// before anything below applies it. A no-op on every other node.
	posturePermissionsDir := h.PermissionsDir
	if posturePermissionsDir == "" {
		posturePermissionsDir = platform.ConfigDir()
	}
	postureRefusals := applySetupPostureFilter(posturePermissionsDir, &config)

	// Only this node's own per-node stream may grant a permission or change
	// the passcode; drop those fields from a shared queue before anything
	// below applies them. A no-op on the per-node stream. This runs after the
	// setup-posture filter: a PC that keeps its own permissions has already
	// dropped every grant (and reported why), so the stronger local rule wins.
	streamRefusals := applyDeviceConfigStreamFilter(job.SourceQueue, &config)

	// Update manifest with new configuration
	if err := h.updateManifest(configDir, &config); err != nil {
		return nil, fmt.Errorf("failed to update manifest: %w", err)
	}

	result := fmt.Sprintf("Manifest updated successfully for device '%s'", config.DeviceName) + streamRefusals + postureRefusals

	// Apply the meeting-capability opt-out (aceteam#5098) when the platform pushed
	// an explicit value. This writes the same persisted meeting.yaml the Control
	// Center toggle and the capability detector read, so the device-config path and
	// the local toggle converge on one effective value (default-on when neither
	// wrote it). Written to platform.ConfigDir() — the per-concern config location,
	// which the detector reads — not h.ConfigDir (the manifest dir).
	if config.MeetingEnabled != nil || config.AudioBackupEnabled != nil || config.MeetingRetentionDays != nil {
		// Load-modify-save: read the current persisted meeting config and set only
		// the fields the platform pushed. A fresh &Meeting{...} would zero every
		// unset field on marshal (no omitempty) — silently disabling streaming and
		// audio backup the moment any device config touched the meeting toggle.
		meeting := citadelconfig.LoadMeeting(platform.ConfigDir())
		if config.MeetingEnabled != nil {
			meeting.MeetingEnabled = *config.MeetingEnabled
		}
		if config.AudioBackupEnabled != nil {
			meeting.AudioBackupEnabled = *config.AudioBackupEnabled
		}
		if config.MeetingRetentionDays != nil {
			meeting.AudioRetentionDays = *config.MeetingRetentionDays
		}
		if err := citadelconfig.SaveMeeting(platform.ConfigDir(), meeting); err != nil {
			result += fmt.Sprintf("\nWarning: failed to persist meeting config: %v", err)
		} else {
			if config.MeetingEnabled != nil {
				result += fmt.Sprintf("\nMeeting capability %s", enabledLabel(*config.MeetingEnabled))
			}
			if config.AudioBackupEnabled != nil {
				result += fmt.Sprintf("\nMeeting audio backup %s", enabledLabel(*config.AudioBackupEnabled))
			}
			if config.MeetingRetentionDays != nil {
				result += fmt.Sprintf("\nMeeting recording retention set to %d days", *config.MeetingRetentionDays)
			}
		}
	}

	// Apply the energy-sampling opt-in (aceteam#6635) when the platform pushed an
	// explicit value. Load-modify-save the same energy.yaml the footprint sampler
	// and the CITADEL_ENERGY_SAMPLING resolution read, so the device-config path
	// and the local toggle converge on one persisted value (default-off when
	// neither wrote it). Written to platform.ConfigDir(), not h.ConfigDir.
	if config.EnergySampling != nil {
		energy := citadelconfig.LoadEnergy(platform.ConfigDir())
		energy.SamplingEnabled = *config.EnergySampling
		if err := citadelconfig.SaveEnergy(platform.ConfigDir(), energy); err != nil {
			result += fmt.Sprintf("\nWarning: failed to persist energy config: %v", err)
		} else {
			result += fmt.Sprintf("\nEnergy sampling %s (takes effect on next worker start)", enabledLabel(*config.EnergySampling))
		}
	}

	// Apply the default-serve appliance-mode opt-in (citadel-cli#628) when the
	// platform pushed an explicit value. Load-modify-save the same
	// default-serve.yaml resolveDefaultServe reads (alongside the env var and
	// manifest default_serve key), so the device-config path and the local
	// toggles converge on one persisted value (default-off when neither wrote
	// it). Written to platform.ConfigDir(), not h.ConfigDir -- this is a
	// per-concern toggle, not a manifest field.
	if config.DefaultServe != nil {
		ds := citadelconfig.LoadDefaultServe(platform.ConfigDir())
		ds.Enabled = *config.DefaultServe
		if err := citadelconfig.SaveDefaultServe(platform.ConfigDir(), ds); err != nil {
			result += fmt.Sprintf("\nWarning: failed to persist default-serve config: %v", err)
		} else {
			result += fmt.Sprintf("\nDefault-serve appliance mode %s (takes effect on next worker start)", enabledLabel(*config.DefaultServe))
		}
	}

	// Apply the egress-relay opt-in (citadel #787) when the platform pushed an
	// explicit value. See applyEgressRelayConfig's doc comment for why this is
	// written to network.GetNodeConfigDir() rather than platform.ConfigDir().
	result += applyEgressRelayConfig(network.GetNodeConfigDir(), &config)

	// Apply the NVR self-heal toggles (citadel-cli#1299) when the platform
	// pushed an explicit value. Written to the same machine-convergent node
	// config dir as the egress relay, so the root-run `citadel work` reads back
	// what an operator or the platform wrote without a systemd-unit edit.
	result += applyNVRConfig(network.GetNodeConfigDir(), &config)

	// Apply the document-parse default (citadel-cli#2298). Written to the node
	// config dir the DOCUMENT_PARSE handler reads: PermissionsDir, which
	// production workers set to that directory, else the machine-convergent
	// resolution.
	docParseDir := h.PermissionsDir
	if docParseDir == "" {
		docParseDir = network.GetNodeConfigDir()
	}
	result += applyDocumentParseConfig(docParseDir, &config)

	// Apply the sensitive-surface permissions + passcode (aceteam#6524) when the
	// platform pushed any of them. Load-modify-save the same permissions.yaml the
	// gateway, terminal/desktop listeners, and Redis handlers read, so the
	// programmatic path and the Control Center converge on one persisted value.
	// Written to h.PermissionsDir, which production workers resolve from the enrolled
	// node's machine-convergent config directory. This is deliberately not
	// platform.ConfigDir(): that path is invoker-scoped and can diverge between a
	// system service and an interactive command. Only fields the platform set are
	// touched; nil pointers leave the persisted value intact.
	if config.ConsoleEnabled != nil || config.DesktopEnabled != nil || config.FilesEnabled != nil || config.ShellEnabled != nil || config.BrowserEnabled != nil || config.NodePasscode != nil {
		permissionsDir := h.PermissionsDir
		if permissionsDir == "" {
			permissionsDir = platform.ConfigDir()
		}
		// Strict: a lenient load reads a damaged file as the defaults, and the
		// full save below would then rewrite every permission from defaults
		// (including turning co-browse public-only off).
		perms, perr := citadelconfig.UpdatePermissions(permissionsDir, func(perms *citadelconfig.Permissions) error {
			for surface, enabled := range config.permissionSurfaces() {
				// Filters may have removed an enable since deadline validation.
				if enabled != nil && surface != "container_host" {
					if err := perms.SetSurface(surface, *enabled, deadlines[surface]); err != nil {
						return err
					}
				}
			}
			if config.NodePasscode != nil {
				// The master PIN (aceteam-ai/citadel-cli#796) is set LOCALLY only, so
				// it never transits AceTeam infra. When one is enrolled, SetPasscode
				// refuses a non-empty set — surface that as an explicit, non-alarming
				// message rather than a generic warning: the platform push is
				// deliberately disabled for this node, not failing.
				if err := perms.SetPasscode(*config.NodePasscode); err != nil {
					if citadelconfig.VaultConfigured != nil && citadelconfig.VaultConfigured() {
						result += "\nNode passcode push ignored: a local master PIN is enrolled (set it locally with 'citadel passcode rotate'; the platform passcode push is disabled)"
					} else {
						result += fmt.Sprintf("\nWarning: failed to set node passcode: %v", err)
					}
				}
			}
			return nil
		})
		if perr != nil {
			result += fmt.Sprintf("\nWarning: permissions not changed: %v", perr)
		} else {
			if config.BrowserEnabled != nil {
				result += fmt.Sprintf("\nBrowser access %s", enabledLabel(*config.BrowserEnabled))
			}
			if config.ConsoleEnabled != nil {
				result += fmt.Sprintf("\nConsole (terminal) access %s", enabledLabel(*config.ConsoleEnabled))
			}
			if config.DesktopEnabled != nil {
				result += fmt.Sprintf("\nDesktop (screen/VNC) access %s", enabledLabel(*config.DesktopEnabled))
			}
			if config.FilesEnabled != nil {
				result += fmt.Sprintf("\nFiles (browse/host) access %s", enabledLabel(*config.FilesEnabled))
			}
			if config.ShellEnabled != nil {
				result += fmt.Sprintf("\nShell (remote command) access %s", enabledLabel(*config.ShellEnabled))
			}
			if config.NodePasscode != nil {
				if perms.HasPasscode() {
					result += "\nNode passcode set"
				} else {
					result += "\nNode passcode cleared (sensitive surfaces re-locked)"
				}
			}
			// Guardrail: an enabled surface with no passcode fails closed. Surface
			// that in the job result so an operator who enabled without a passcode
			// understands why access is still denied.
			if (perms.Console || perms.Desktop || perms.Browser || perms.Files || perms.Shell) && !perms.HasPasscode() {
				result += "\nNote: a sensitive surface is enabled but no passcode is set — access stays denied until a passcode is set"
			}
		}
	}

	if config.ContainerHostEnabled != nil {
		if err := persistContainerHostPermission(h.PermissionsDir, config.ContainerHostEnabled); err != nil {
			return nil, err
		}
		result += fmt.Sprintf("\nContainer hosting %s", enabledLabel(*config.ContainerHostEnabled))
	}

	if config.CobrowsePublicOnly != nil {
		permissionsDir := h.PermissionsDir
		if permissionsDir == "" {
			permissionsDir = platform.ConfigDir()
		}
		result += applyCobrowsePublicOnly(permissionsDir, *config.CobrowsePublicOnly)
	}

	// Start services if autoStartServices is enabled
	if config.AutoStartServices && len(config.Services) > 0 {
		if err := h.startServices(configDir, config.Services); err != nil {
			return []byte(result + "\nFailed to start services: " + err.Error()), err
		}
		result += fmt.Sprintf("\nStarted %d service(s): %v", len(config.Services), config.Services)
	}

	// Handle VNC enable/disable (non-fatal: log warning and continue)
	if config.VNCEnabled {
		vncMgr := platform.GetVNCManager()
		if !vncMgr.IsInstalled() {
			if err := vncMgr.Install(); err != nil {
				result += fmt.Sprintf("\nWarning: failed to install VNC server: %v", err)
			}
		}
		if vncMgr.IsInstalled() {
			// Use provided password or generate one
			pw := config.VNCPassword
			if pw == "" {
				generated, err := platform.GenerateVNCPassword()
				if err != nil {
					result += fmt.Sprintf("\nWarning: failed to generate VNC password: %v", err)
				} else {
					pw = generated
				}
			}
			if pw != "" {
				if err := vncMgr.Configure(pw, platform.DefaultVNCPort); err != nil {
					result += fmt.Sprintf("\nWarning: failed to configure VNC: %v", err)
				}
				if err := vncMgr.Start(); err != nil {
					result += fmt.Sprintf("\nWarning: failed to start VNC: %v", err)
				} else {
					result += fmt.Sprintf("\nVNC server enabled on port %d", platform.DefaultVNCPort)
				}
			}
		}
	} else {
		vncMgr := platform.GetVNCManager()
		if vncMgr.IsRunning() {
			if err := vncMgr.Stop(); err != nil {
				result += fmt.Sprintf("\nWarning: failed to stop VNC: %v", err)
			} else {
				result += "\nVNC server disabled"
			}
		}
	}

	return []byte(result), nil
}

// CitadelManifest represents the citadel.yaml configuration file.
//
// It mirrors every field cmd/manifest.go's CitadelManifest models (org_id,
// capabilities, pinned_services, per-service type/port/desired_status):
// updateManifest round-trips the whole document through this struct, so any
// field missing here would be silently DROPPED from citadel.yaml on every
// APPLY_DEVICE_CONFIG (#528; pinned_services itself was exactly this failure
// mode until #850 added it here). Capabilities is kept as a raw yaml.Node so
// its structure survives without duplicating cmd's types (a VALUE node, not
// *yaml.Node: yaml.v3 does not populate pointer-to-Node fields on decode, so a
// pointer would silently drop the section again).
type CitadelManifest struct {
	Node struct {
		Name  string   `yaml:"name"`
		Tags  []string `yaml:"tags"`
		OrgID string   `yaml:"org_id,omitempty"`
	} `yaml:"node"`
	Services     []ManifestService `yaml:"services,omitempty"`
	Config       ManifestConfig    `yaml:"config,omitempty"`
	Capabilities yaml.Node         `yaml:"capabilities,omitempty"`
	// PinnedServices is the node-wide preemption allowlist (citadel-cli#577),
	// mirroring cmd/manifest.go CitadelManifest.PinnedServices. Missing here
	// until #850: APPLY_DEVICE_CONFIG silently dropped a node's pins on every
	// device-config apply, since this struct is what updateManifest round-trips
	// the whole citadel.yaml through.
	PinnedServices []string `yaml:"pinned_services,omitempty"`
	// EvictableExternalUnits mirrors cmd/manifest.go CitadelManifest's host-unit
	// reservation allowlist (citadel-cli#2368). Modeled here so APPLY_DEVICE_CONFIG
	// round-trips cannot drop either the allowlist or an active eviction marker.
	EvictableExternalUnits []ManifestExternalUnit `yaml:"evictable_external_units,omitempty"`
	// DefaultServe mirrors cmd/manifest.go CitadelManifest.DefaultServe
	// (citadel-cli#628). Modeled here for the same #850 reason as
	// PinnedServices above: this struct is what updateManifest round-trips
	// citadel.yaml through, so an operator-set default_serve: true key would
	// otherwise be silently dropped by the next APPLY_DEVICE_CONFIG.
	DefaultServe bool `yaml:"default_serve,omitempty"`
	// ModelStore / ModelStoreAllowForeignOwner mirror cmd/manifest.go
	// CitadelManifest (aceteam-ai/citadel-cli#2203). Modeled here for the same
	// #850 reason as PinnedServices: updateManifest round-trips the whole
	// citadel.yaml through this struct, so an operator-set model_store would
	// otherwise be silently dropped by the next APPLY_DEVICE_CONFIG.
	ModelStore                  map[string]string `yaml:"model_store,omitempty"`
	ModelStoreAllowForeignOwner []string          `yaml:"model_store_allow_foreign_owner,omitempty"`
	// PinnedModels and AgentsProbeUser mirror cmd/manifest.go CitadelManifest
	// (citadel #682 P5 and aceteam #8993). They were missing here, so every
	// APPLY_DEVICE_CONFIG silently removed a node's pinned cache models and its
	// explicit agents-probe user (citadel-cli#2232). APPLY_DEVICE_CONFIG only
	// preserves them; DeviceConfig has no field that sets either.
	PinnedModels    []string `yaml:"pinned_models,omitempty"`
	AgentsProbeUser string   `yaml:"agents_probe_user,omitempty"`
	// InferenceConcurrency mirrors cmd/manifest.go CitadelManifest
	// (aceteam-ai/aceteam#16052 C1). Modeled here for the same #850 reason as
	// PinnedServices: an APPLY_DEVICE_CONFIG round-trip must not drop a node's
	// batched inference limits.
	InferenceConcurrency *ManifestInferenceConcurrency `yaml:"inference_concurrency,omitempty"`
}

// ManifestInferenceConcurrency mirrors worker.InferenceConcurrency (the
// worker package imports this one, so the type cannot be shared).
type ManifestInferenceConcurrency struct {
	Engines map[string]int `yaml:"engines,omitempty"`
	Models  map[string]int `yaml:"models,omitempty"`
}

// ManifestService represents a service entry in the manifest. DesiredStatus is
// the durable stop marker (see cmd/manifest.go Service.DesiredStatus): it must
// round-trip through APPLY_DEVICE_CONFIG or a dashboard config save would
// silently resurrect stopped services on the next boot (#528). EvictedByJob /
// EvictedPriorStatus are the citadel-cli#832 reservation markers (see
// cmd/manifest.go Service for the full explanation) — they must round-trip
// here for the same reason: a config apply mid-reservation must not silently
// drop the tag that lets Release/reconcile restore the right service.
// ManifestExternalUnit mirrors cmd/manifest.go ExternalUnit (citadel-cli#2368).
type ManifestExternalUnit struct {
	Unit          string   `yaml:"unit"`
	EvictedByJob  string   `yaml:"evicted_by_job,omitempty"`
	EvictedModels []string `yaml:"evicted_models,omitempty"`
	EvictedUntil  string   `yaml:"evicted_until,omitempty"`
}

type ManifestService struct {
	Name               string `yaml:"name"`
	Type               string `yaml:"type,omitempty"`
	ComposeFile        string `yaml:"compose_file"`
	Port               int    `yaml:"port,omitempty"`
	DesiredStatus      string `yaml:"desired_status,omitempty"`
	EvictedByJob       string `yaml:"evicted_by_job,omitempty"`
	EvictedPriorStatus string `yaml:"evicted_prior_status,omitempty"`
	// EvictedModels/EvictedUntil mirror cmd/manifest.go Service (citadel-cli#2368).
	EvictedModels []string `yaml:"evicted_models,omitempty"`
	EvictedUntil  string   `yaml:"evicted_until,omitempty"`
	// Bind is the aceteam-ai/citadel-cli#1023 per-service host-bind escape hatch
	// ("all"/"loopback"), mirroring cmd/manifest.go Service.Bind. It MUST be
	// modeled here for the same #528/#850 reason as DesiredStatus above:
	// updateManifest round-trips the whole citadel.yaml through this struct, so a
	// field missing here is silently DROPPED on every APPLY_DEVICE_CONFIG -- an
	// operator's `bind: all` opt-in would vanish on the next dashboard config
	// save (aceteam-ai/citadel-cli#1060).
	Bind string `yaml:"bind,omitempty"`
	// OllamaMaxLoadedModels mirrors cmd/manifest.go Service.OllamaMaxLoadedModels:
	// the aceteam-ai/citadel-cli#1209 per-service ollama residency policy
	// (OLLAMA_MAX_LOADED_MODELS), a *int so nil (unset) is distinguishable from an
	// explicit 0. It MUST be modeled here for the same #528/#850 reason as Bind
	// above: updateManifest round-trips the whole citadel.yaml through this struct,
	// so a field missing here is silently DROPPED on every APPLY_DEVICE_CONFIG --
	// the policy would vanish on the next dashboard config save.
	OllamaMaxLoadedModels *int `yaml:"ollama_max_loaded_models,omitempty"`
	// OllamaKeepAlive/OllamaPreload mirror cmd/manifest.go (citadel-cli#1560);
	// modeled here so updateManifest/APPLY_DEVICE_CONFIG round-trips keep them.
	OllamaKeepAlive *string  `yaml:"ollama_keep_alive,omitempty"`
	OllamaPreload   []string `yaml:"ollama_preload,omitempty"`
	// Threads mirrors cmd/manifest.go Service.Threads: the aceteam-ai/citadel-cli#1269
	// per-service CPU thread opt-in for the tei embedding service
	// (CITADEL_TEI_NUM_THREADS). A *int so nil (unset) is distinguishable from an
	// explicit 0 (auto). It MUST be modeled here for the same #528/#850 reason as
	// Bind/OllamaMaxLoadedModels above: updateManifest round-trips the whole
	// citadel.yaml through this struct, so a field missing here is silently
	// DROPPED on every APPLY_DEVICE_CONFIG.
	Threads *int `yaml:"threads,omitempty"`
	// ExtraArgs mirrors cmd/manifest.go Service.ExtraArgs (aceteam-ai/citadel-cli#2200).
	// It MUST be modeled here for the same #528/#850 reason as Bind/Threads
	// above: updateManifest round-trips the whole citadel.yaml through this
	// struct, so a field missing here is silently DROPPED on every
	// APPLY_DEVICE_CONFIG.
	ExtraArgs []string `yaml:"extra_args,omitempty"`
	// MemoryLimit mirrors cmd/manifest.go Service.MemoryLimit
	// (aceteam-ai/citadel-cli#2171). It MUST be modeled here for the same
	// #528/#850 reason as ExtraArgs above.
	MemoryLimit string `yaml:"memory_limit,omitempty"`
	// IdleUnloadAfter mirrors cmd/manifest.go Service.IdleUnloadAfter
	// (citadel-cli#2884). It MUST be modeled here for the same #528/#850
	// reason as ExtraArgs above.
	IdleUnloadAfter string `yaml:"idle_unload_after,omitempty"`
	// GPU / PreemptedBy / PreemptReason mirror cmd/manifest.go Service (GPU
	// arbitration). Modeled here for the same reason: a config apply must not
	// drop a service's gpu block, or the marker that lets a preempted service
	// be restored when its preemptor stops.
	GPU           *status.GPURequirement `yaml:"gpu,omitempty"`
	PreemptedBy   string                 `yaml:"preempted_by,omitempty"`
	PreemptReason string                 `yaml:"preempt_reason,omitempty"`
}

// ManifestConfig represents additional configuration in the manifest.
type ManifestConfig struct {
	SSHEnabled              bool `yaml:"ssh_enabled,omitempty"`
	HealthMonitoringEnabled bool `yaml:"health_monitoring_enabled,omitempty"`
	AlertOnOffline          bool `yaml:"alert_on_offline,omitempty"`
	AlertOnHighTemp         bool `yaml:"alert_on_high_temp,omitempty"`
	VNCEnabled              bool `yaml:"vnc_enabled,omitempty"`
}

// updateManifest updates the citadel.yaml with the new configuration.
func (h *ConfigHandler) updateManifest(configDir string, config *DeviceConfig) error {
	manifestPath := filepath.Join(configDir, "citadel.yaml")

	// Read existing manifest or create new one
	var manifest CitadelManifest
	if data, err := os.ReadFile(manifestPath); err == nil {
		if err := yaml.Unmarshal(data, &manifest); err != nil {
			return fmt.Errorf("failed to parse existing manifest: %w", err)
		}
	}

	// Update node name if provided
	if config.DeviceName != "" {
		manifest.Node.Name = config.DeviceName
	}

	// Update tags
	if len(config.CustomTags) > 0 {
		// Merge custom tags with existing base tags
		baseTags := []string{"gpu", "provisioned-by-citadel"}
		manifest.Node.Tags = append(baseTags, config.CustomTags...)
	}

	// Update services: MERGE the config's service list into the existing one
	// (#528). The previous implementation did `manifest.Services = nil` and
	// rebuilt from config.Services alone, which (a) wiped every durable
	// desired_status stop marker and (b) dropped every service the onboarding
	// wizard doesn't know about -- most importantly module-installed services
	// (registered via MODULE_SET / `citadel module install`), which would be
	// silently de-registered by any dashboard config save. The wizard config is
	// therefore treated as ADDITIVE for the service list: listed services are
	// materialized and registered if missing, existing entries (and their
	// DesiredStatus/Type/Port) are preserved untouched, and removal remains the
	// job of the explicit uninstall paths (MODULE_SET, `citadel module remove`).
	servicesDir := filepath.Join(configDir, "services")
	os.MkdirAll(servicesDir, 0755)

	existing := make(map[string]bool, len(manifest.Services))
	for _, s := range manifest.Services {
		existing[s.Name] = true
	}
	for _, svcName := range config.Services {
		// Validate service name to prevent path traversal
		if !serviceNamePattern.MatchString(svcName) {
			continue // Skip invalid service names
		}

		// Check if service is available in the whitelist
		if _, ok := services.ServiceMap[svcName]; !ok {
			continue // Skip unknown services
		}

		// Reuse the worker's host selection, known-file replacement and stamp
		// repair. A config save must not reset a working CPU compose to GPU.
		if err := h.materializeServiceCompose(configDir, svcName); err != nil {
			return fmt.Errorf("failed to materialize compose for %s: %w", svcName, err)
		}

		if existing[svcName] {
			continue // Already registered: preserve the entry as-is.
		}
		manifest.Services = append(manifest.Services, ManifestService{
			Name:        svcName,
			ComposeFile: filepath.Join("./services", svcName+".yml"),
		})
		existing[svcName] = true
	}

	// Update config options
	manifest.Config = ManifestConfig{
		SSHEnabled:              config.SSHEnabled,
		HealthMonitoringEnabled: config.HealthMonitoringEnabled,
		AlertOnOffline:          config.AlertOnOffline,
		AlertOnHighTemp:         config.AlertOnHighTemp,
		VNCEnabled:              config.VNCEnabled,
	}

	// Write updated manifest
	data, err := yaml.Marshal(&manifest)
	if err != nil {
		return fmt.Errorf("failed to marshal manifest: %w", err)
	}

	if err := os.WriteFile(manifestPath, data, 0600); err != nil {
		return fmt.Errorf("failed to write manifest: %w", err)
	}

	return nil
}

// applyDeviceConfigComposeEnv returns base with the node workspace exported as
// CITADEL_WORKSPACE. The APPLY_DEVICE_CONFIG start path does not route through
// ServiceHandler.composeEnv, so without this it would rely on each compose
// file's default (or fail transcribe's :? guard). Split out so the environment
// contract is unit-testable without a container runtime.
func (h *ConfigHandler) applyDeviceConfigComposeEnv(base []string) []string {
	env := append([]string(nil), base...)
	if h.WorkspaceDir != "" {
		// Append (exec.Cmd uses the last duplicate) so the resolved workspace
		// overrides a stale inherited CITADEL_WORKSPACE.
		env = append(env, "CITADEL_WORKSPACE="+h.WorkspaceDir)
	}
	return env
}

// deviceConfigServiceManifestEnv appends the manifest-derived per-service env
// entries for the APPLY_DEVICE_CONFIG compose-up: the #1023 bind opt-in, the
// #1269 tei image/threads entries, the #2200 validated extra_args and the
// #2203 model_store mount. Best-effort: a refused extra_args/model_store list
// degrades to its explicit empty entry and is logged, never fails the start.
// Split out so this call site's env contract is unit-testable without a
// container runtime (aceteam-ai/citadel-cli#2218).
func deviceConfigServiceManifestEnv(env []string, manifestPath, svcName string) []string {
	// Honor an operator's aceteam-ai/citadel-cli#1023 `bind:` opt-in here too
	// (this APPLY_DEVICE_CONFIG compose-up does not route through
	// ServiceHandler.serviceStart, the primary bind-injection site). Best-effort
	// per-service: without it the compose ${CITADEL_<SVC>_BIND:-127.0.0.1}
	// default keeps the engine loopback-only, so a bind unset / unreadable
	// manifest simply falls through to loopback (aceteam-ai/citadel-cli#1060).
	env = append(env, bindEnvForService(svcName, manifestServiceBindFromFile(manifestPath, svcName))...)
	// aceteam-ai/citadel-cli#1269: GPU-aware tei image tag (so this onboarding
	// compose-up picks the same CUDA image serviceStart would, no recreate
	// flip-flop) + the manifest `threads:` CPU opt-in. No-op for non-tei.
	env = append(env, teiComposeEnvEntries(svcName, manifestServiceThreadsFromFile(manifestPath, svcName))...)
	// aceteam-ai/citadel-cli#2200: the manifest's validated llama-server
	// extra_args (llamacpp/bonsai), or an explicit empty entry so an ambient
	// value cannot reach the engine. A refused list degrades to the empty entry.
	// aceteam-ai/citadel-cli#2171: the manifest memory cap (explicit empty
	// entry otherwise). A refused value starts uncapped here, logged.
	env, mlErr := memoryLimitComposeEnvFromManifest(env, manifestPath, svcName)
	if mlErr != nil {
		clilog.Writef("warning", "memory_limit for %s ignored: %v", svcName, mlErr)
	}
	env, eaErr := extraArgsComposeEnvFromManifest(env, manifestPath, svcName)
	if eaErr != nil {
		clilog.Writef("warning", "extra_args for %s ignored: %v", svcName, eaErr)
	}
	// aceteam-ai/citadel-cli#2203: the manifest's model_store mount (explicit
	// empty entries otherwise). A refused store degrades to the default mount
	// here; MODEL_CACHE_PULL refuses the same store.
	env, msErr := modelStoreComposeEnvFromManifest(env, manifestPath, svcName)
	if msErr != nil {
		clilog.Writef("warning", "model_store for %s ignored: %v", svcName, msErr)
	}
	return env
}

// refuseEmptyWorkspaceForComposeUp is the aceteam-ai/citadel-cli#2067 guard
// for the APPLY_DEVICE_CONFIG start path: an unresolved workspace fails the
// start loudly instead of injecting no CITADEL_WORKSPACE and letting a
// workspace-binding compose file (meeting's :- default) bind the home default
// of whoever runs compose. Split out so the contract is unit-testable without
// a container runtime.
func (h *ConfigHandler) refuseEmptyWorkspaceForComposeUp(serviceName string) error {
	if h.WorkspaceDir == "" {
		return fmt.Errorf("cannot start %s: node workspace unresolved; refusing compose up -- a workspace bind would silently fall back to the compose file's default (#2067)", serviceName)
	}
	return nil
}

// startServices starts the configured services using docker compose.
func (h *ConfigHandler) startServices(configDir string, serviceNames []string) error {
	servicesDir := filepath.Join(configDir, "services")
	// Reconcile existing embedded CPU/GPU files before any runtime probe or up.
	// This also covers callers that did not just run updateManifest.
	for _, name := range serviceNames {
		if !serviceNamePattern.MatchString(name) {
			continue
		}
		handler := NewServiceHandler(configDir)
		handler.gpuCount = h.gpuCount
		if reason := handler.cudaStartRefusal(name); reason != "" {
			return fmt.Errorf("cannot start %s", reason)
		}
		if !services.HasCPUComposeVariant(name) {
			continue
		}
		if _, err := os.Stat(filepath.Join(servicesDir, name+".yml")); err != nil {
			continue
		}
		if err := h.materializeServiceCompose(configDir, name); err != nil {
			return err
		}
	}

	// Preflight (citadel #767): this is the FRESH-NODE FIRST START path
	// (citadel init -> onboarding wizard -> autoStartServices), the exact
	// scenario the issue reports (macOS, docker installed via Homebrew but
	// not linked while colima ran healthy). Checked once, not per-service --
	// every iteration below drives the resolved runtime (rt.ComposeCommand).
	// Refuse ONLY when the engine CLI is missing (the compose exec below would
	// fail immediately anyway); a daemon that failed to answer the preflight's
	// probe is logged as a warning and every service below still attempts to
	// start, since it may simply be slow and each compose-up call already
	// surfaces the engine's own error if it truly is unreachable -- see
	// platform.PreflightDockerStart.
	//
	// Resolve the container runtime once, before the loop, and drive the
	// preflight, legacy cleanup, and each compose up through it. Byte-identical
	// to the prior hardcoded "docker" path on a docker node; consistent on podman.
	rt := catalog.SelectContainerRuntime()
	if refuseErr, warning := platform.PreflightDockerStart(rt.EngineBin); refuseErr != nil {
		return refuseErr
	} else if warning != "" {
		clilog.Writef("warning", "docker preflight before APPLY_DEVICE_CONFIG service start: %s", warning)
	}

	for _, svcName := range serviceNames {
		// Validate service name to prevent path traversal
		if !serviceNamePattern.MatchString(svcName) {
			continue // Skip invalid service names
		}

		composeFile := filepath.Join(servicesDir, svcName+".yml")

		// Check if compose file exists
		if _, err := os.Stat(composeFile); os.IsNotExist(err) {
			continue
		}

		// Transitional (#528): remove any container still under the legacy
		// "citadel-<svcName>" project so the no-`-p` up below does not conflict
		// on the pinned container_name.
		compose.RemoveLegacyProjectContainers(rt.EngineBin, svcName)

		// Start the service. No -p: the default compose project (dir basename,
		// "services") is the standardized convention shared with the boot/run/
		// stop/job paths and the no-`-p` status reads (#528). The old
		// `-p citadel-<name>` here created containers the stop paths could not
		// see.
		// Pass the sibling config env (<name>.env) explicitly so a previously
		// persisted model selection (#530) and any install-time config resolve;
		// docker compose only auto-loads a file literally named ".env". Args carry
		// no leading "compose": rt.ComposeCommand supplies the front-end prefix.
		// aceteam-ai/citadel-cli#2067: refuse when the workspace cannot be
		// resolved; this up must not inject no CITADEL_WORKSPACE and let a
		// workspace-binding compose fall back to its :- home default.
		if err := h.refuseEmptyWorkspaceForComposeUp(svcName); err != nil {
			return err
		}
		if err := rt.PreflightNetworkNone(composeFile); err != nil {
			return fmt.Errorf("cannot start %s: %w", svcName, err)
		}
		composeArgs := []string{"-f", composeFile}
		composeArgs = append(composeArgs, compose.EnvFileArgs(composeFile)...)
		composeArgs = append(composeArgs, "up", "-d")
		cmd := rt.ComposeCommand(composeArgs...)

		// Set working directory for relative paths in compose files
		cmd.Dir = configDir

		// Start from the process env and supply the citadel-owned host ports so
		// compose files that defer their host publish to ${CITADEL_*_HOST_PORT}
		// (llamacpp/vllm/extraction) resolve. Also export the resolved workspace
		// so the meeting/transcribe workspace bind never falls back to a compose
		// default (#1783).
		env := h.applyDeviceConfigComposeEnv(append(os.Environ(), services.HostPortEnv()...))
		manifestPath := filepath.Join(configDir, "citadel.yaml")
		// Bind, tei image/threads, extra_args and model_store entries from the
		// manifest, each best-effort (see the function for the per-entry rules).
		env = deviceConfigServiceManifestEnv(env, manifestPath, svcName)
		// PUID/PGID = this node process's uid/gid, so the meeting media stack runs
		// as the node owner and writes node-owned files into bind-mounted dirs
		// (see composeEnv in service_handler.go). Guarded so a non-POSIX host never
		// emits PUID=-1.
		if uid := os.Getuid(); uid >= 0 {
			env = append(env, fmt.Sprintf("PUID=%d", uid), fmt.Sprintf("PGID=%d", os.Getgid()))
		}
		// Configure GPU runtime if on Linux
		if platform.IsLinux() {
			env = append(env, "DOCKER_DEFAULT_RUNTIME=nvidia")
		}
		// Normalize the aceteam-ai/citadel-cli#1209 policy after every other env
		// entry. This APPLY_DEVICE_CONFIG path is best-effort: a negative value is
		// logged and becomes explicit empty, as do missing/unreadable manifests,
		// so hostile shell/.env values cannot silently become node policy.
		env, policyErr := composeEnvForAppliedService(env, manifestPath, svcName)
		if policyErr != nil {
			clilog.Writef("warning", "ollama policy for %s: %v; using engine default", svcName, policyErr)
		}
		cmd.Env = env

		output, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("failed to start %s: %w\nOutput: %s", svcName, err, string(output))
		}
		// citadel-cli#1560: best-effort async ollama preload from the manifest.
		if ka, models := ollamaKeepAlivePolicyFromFile(manifestPath, svcName); len(models) > 0 {
			startOllamaPreload(svcName, ka, models, func(f string, a ...any) { clilog.Writef("info", f, a...) })
		}
	}

	return nil
}

// Ensure ConfigHandler implements JobHandler
var _ JobHandler = (*ConfigHandler)(nil)

// persistContainerHostPermission deliberately has no invoker-home fallback:
// this owner capability belongs to the enrolled machine configuration.
func persistContainerHostPermission(dir string, enabled *bool) error {
	if enabled == nil {
		return nil
	}
	if *enabled {
		return fmt.Errorf("container hosting can only be enabled locally by the node owner")
	}
	if dir == "" {
		return fmt.Errorf("container hosting requires a configured permission directory")
	}
	_, err := citadelconfig.UpdatePermissions(dir, func(p *citadelconfig.Permissions) error {
		return p.SetSurface("container_host", false, nil)
	})
	return err
}

func (c *DeviceConfig) permissionSurfaces() map[string]*bool {
	return map[string]*bool{
		"browser": c.BrowserEnabled, "desktop": c.DesktopEnabled, "files": c.FilesEnabled,
		"console": c.ConsoleEnabled, "shell": c.ShellEnabled, "container_host": c.ContainerHostEnabled,
	}
}

func (c *DeviceConfig) permissionDeadlines() (map[string]*time.Time, error) {
	deadlines := make(map[string]*time.Time)
	for surface, value := range c.ExpiresAt {
		enabled, ok := c.permissionSurfaces()[surface]
		if !ok || enabled == nil {
			return nil, fmt.Errorf("expiresAt.%s requires an explicit permission change", surface)
		}
		// A disable wins even if its unused deadline is malformed.
		if !*enabled {
			continue
		}
		deadline, err := time.Parse(time.RFC3339, value)
		if err != nil || deadline.IsZero() {
			return nil, fmt.Errorf("expiresAt.%s must be a nonzero RFC 3339 timestamp", surface)
		}
		deadlines[surface] = &deadline
	}
	return deadlines, nil
}

func (h *ConfigHandler) materializeServiceCompose(configDir, name string) error {
	handler := NewServiceHandler(configDir)
	handler.gpuCount = h.gpuCount
	return handler.ensureEmbeddedComposeFile(name)
}
