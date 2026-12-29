// Package config provides configuration types for Citadel node settings.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"
)

// Permissions controls which capabilities are exposed through the HTTPS gateway
// and the mesh remote-access listeners.
//
// Posture is split by risk (aceteam#6524):
//
//   - Sensitive remote-access surfaces — Console (terminal/shell), Desktop
//     (VNC/screenshot/actions), and Files (filesystem browse/host) — are
//     **default-DENY, opt-in**. A freshly joined node does NOT expose them: it
//     neither advertises them nor serves the corresponding jobs until the
//     operator explicitly enables each one. This flips the previous default-on
//     model, which put a machine's console/screen/files on the org mesh the
//     moment it joined (the White Whale onboarding landmine). Shell (arbitrary
//     code as root) was already default-deny (#6149, Phase 0).
//   - Lower-stakes surfaces — Services, SSH, Provision — keep the default-on
//     (opt-out) model. They mediate node operation the org already owns and do
//     not expose the operator's interactive machine surface the way
//     console/desktop/files do.
//
// Enabling a sensitive surface is NOT the same as opening it to anyone on the
// org mesh: a per-node passcode (PasscodeHash) gates actual access. "Enabled"
// means "reachable IF you also present the node passcode." A capability that is
// enabled but has no passcode set fails CLOSED (access denied) — enablement
// without a passcode never silently opens the surface.
type Permissions struct {
	// ContainerHost is a separate owner-granted capability, never implied by Shell or Files.
	ContainerHost bool `yaml:"container_host" json:"container_host"`
	// Runtime is operator configuration, never a container job argument.
	ContainerRuntime string `yaml:"container_runtime,omitempty" json:"container_runtime,omitempty"`
	// Egress proxy is node-owned configuration, never a job or device grant value.
	ContainerEgressProxyURL string `yaml:"container_egress_proxy_url,omitempty" json:"container_egress_proxy_url,omitempty"`
	// Mandatory owner-local ceilings; absent values keep the native host inactive.
	ContainerMaxQuotaBytes  int64   `yaml:"container_max_quota_bytes,omitempty" json:"container_max_quota_bytes,omitempty"`
	ContainerMaxVolumes     int     `yaml:"container_max_volumes,omitempty" json:"container_max_volumes,omitempty"`
	ContainerMaxMemoryBytes int64   `yaml:"container_max_memory_bytes,omitempty" json:"container_max_memory_bytes,omitempty"`
	ContainerMaxPids        int64   `yaml:"container_max_pids,omitempty" json:"container_max_pids,omitempty"`
	ContainerMaxCPUs        float64 `yaml:"container_max_cpus,omitempty" json:"container_max_cpus,omitempty"`
	ContainerMinFreeBytes   int64   `yaml:"container_min_free_bytes,omitempty" json:"container_min_free_bytes,omitempty"`

	Console     bool `yaml:"console" json:"console"`                               // Terminal WebSocket access (default-deny, opt-in)
	Browser     bool `yaml:"browser" json:"browser"`                               // Isolated co-browse sessions (default-deny, opt-in)
	Desktop     bool `yaml:"desktop" json:"desktop"`                               // VNC, screenshots, actions (default-deny, opt-in)
	Files       bool `yaml:"files" json:"files"`                                   // File browser API (default-deny, opt-in)
	Services    bool `yaml:"services" json:"services"`                             // Service list/management (default-on, opt-out)
	SSH         bool `yaml:"ssh" json:"ssh"`                                       // SSH authorized_keys sync (default-on, opt-out)
	Provision   bool `yaml:"provision" json:"provision"`                           // Container provisioning API (default-on, opt-out)
	Shell       bool `yaml:"shell" json:"shell"`                                   // SHELL_COMMAND job execution (default-deny, opt-in)
	HostNetwork bool `yaml:"host_network,omitempty" json:"host_network,omitempty"` // Service host networking (default-deny, local opt-in)

	// ExpiresAt holds optional node-clock deadlines for enabled surfaces.
	// Absence means permanent. Gates must use a freshly loaded policy.
	ExpiresAt map[string]time.Time `yaml:"expires_at,omitempty" json:"expires_at,omitempty"`
	// BrowserInherited keeps a legacy Desktop grant linked across saves until
	// the owner explicitly sets Browser. It is local policy metadata only.
	BrowserInherited bool `yaml:"browser_inherited,omitempty" json:"-"`

	// Harness is the local saved setting for the future typed harness driver.
	// Default off, independent of Shell and all other access surfaces. This
	// setting alone does not register jobs, launch a harness or grant admission.
	Harness bool `yaml:"harness,omitempty" json:"harness,omitempty"`

	// Streams lets the worker run `citadel stream serve` for definitions in
	// the node-local stream store. Default off and local only: no remote
	// config path sets it. File sources also need StreamSettings.AllowedPaths.
	Streams bool `yaml:"streams,omitempty" json:"streams,omitempty"`

	// ComputerUse lets this node register computer-use targets and probe
	// them (citadel-cli#2582). Default off and local only: no remote config
	// path sets it, and `citadel permission computer-use` is its only writer.
	ComputerUse bool `yaml:"computer_use,omitempty" json:"computer_use,omitempty"`

	// WorkspaceUncappedDisk is the owner's opt-in to run a GPU workspace with
	// no disk limit when the container storage cannot enforce one
	// (citadel-cli#2505). Default off and local only: no remote config path
	// sets it, since a workspace tenant must not lift their own limit.
	WorkspaceUncappedDisk bool `yaml:"workspace_uncapped_disk,omitempty" json:"workspace_uncapped_disk,omitempty"`

	// ShareCompute lets a setup-page PC (SetupPosture set) run the compute
	// job types, embeddings and local inference, for AceTeam
	// (citadel-cli#1932). Default off. Only the human at the PC turns it on:
	// the setup page, the local viewer or `citadel permission share-compute`.
	// No remote config path sets it. On a node without the posture it changes
	// nothing.
	ShareCompute bool `yaml:"share_compute,omitempty" json:"share_compute,omitempty"`

	// CobrowsePublicOnly runs every remote (node-wide) co-browse session behind
	// an egress guard that refuses loopback, private, link-local and mesh
	// addresses, so a remote agent cannot reach this machine's home network
	// (citadel-cli#1867 C4b). Absent or false keeps the historical behavior,
	// since server nodes may legitimately browse an intranet. Read live at
	// every session start. Remote config may turn it on; only a local command
	// turns it off. HTTP_PROXY and WEB_FETCH honor it too, read at every job
	// (citadel-cli#1881): they then reach public destinations only, whatever
	// allow_private or the local port allowlist say.
	CobrowsePublicOnly bool `yaml:"cobrowse_public_only,omitempty" json:"cobrowse_public_only,omitempty"`

	// SetupPosture marks a PC connected to AceTeam from the local setup page
	// (citadel-cli#1867 C5). While it is set, remote APPLY_DEVICE_CONFIG may
	// turn surfaces off but never on and may not push a passcode, and the
	// worker refuses the job types that start software on the PC
	// (worker.setupPostureRefusedJobTypes). Only the human at the PC (the setup
	// page, the local viewer, the `citadel permission` CLI) grants Files or
	// Shell. Absent on every other node, so fleet behavior is unchanged.
	SetupPosture string `yaml:"setup_posture,omitempty" json:"setup_posture,omitempty"`

	// PasscodeHash is the bcrypt hash of the per-node passcode that gates the
	// sensitive remote-access surfaces (console/desktop/files). It is never the
	// plaintext PIN — bcrypt embeds its own salt, so no separate salt field is
	// stored. Empty means no passcode is set, in which case every sensitive
	// surface fails closed even if its bool is true (see VerifyPasscode).
	PasscodeHash string `yaml:"passcode_hash,omitempty" json:"passcode_hash,omitempty"`
}

const permissionsFile = "permissions.yaml"

// SetupPostureCobrowseOnly is the SetupPosture a setup-page enrollment writes.
const SetupPostureCobrowseOnly = "cobrowse_only"

// SetupPostureActive reports whether configDir's permissions file carries a
// SetupPosture. A file that cannot be parsed counts as carrying one when the
// key appears in it, so damage never silently lifts the posture, while a
// damaged file on a node that never had one keeps today's behavior. A file
// this process cannot read at all (for example one a root process saved on a
// fleet node) reads as no posture, as it does for every other permission; a
// setup-page PC's file belongs to its own user.
func SetupPostureActive(configDir string) bool {
	p, err := LoadPermissionsStrict(configDir)
	if err == nil {
		return p.SetupPosture != ""
	}
	data, rerr := os.ReadFile(filepath.Join(configDir, permissionsFile))
	return rerr == nil && strings.Contains(string(data), "setup_posture")
}

// bcryptPasscodeCost is deliberately the library default. The passcode is a
// short interactive PIN, not a password database, and verification runs on the
// node's access path; the default cost keeps that check fast while still salting
// + stretching so a leaked permissions.yaml does not reveal the PIN.
const bcryptPasscodeCost = bcrypt.DefaultCost

// DefaultPermissions returns the default node posture: the sensitive
// remote-access surfaces (Console, Desktop, Browser, Files, Shell) are DISABLED, and the
// lower-stakes operational surfaces (Services, SSH, Provision) are enabled.
//
// Default-deny for console/desktop/files is intentional (aceteam#6524): joining
// the fabric to serve a model must never, by itself, put the operator's
// terminal, screen, or filesystem on the org mesh. The operator opts each one in
// explicitly (Control Center or APPLY_DEVICE_CONFIG) and sets a passcode.
func DefaultPermissions() *Permissions {
	return &Permissions{
		Console:   false,
		Desktop:   false,
		Files:     false,
		Services:  true,
		SSH:       true,
		Provision: true,
		Shell:     false,
		Harness:   false,
	}
}

// LoadPermissions reads permissions from the config directory.
// If the file doesn't exist, returns defaults (see DefaultPermissions:
// console/desktop/browser/files/shell disabled, services/ssh/provision enabled).
// Partial files preserve defaults for absent keys (unmarshal into a
// pre-initialized struct), so a config that predates a key keeps its default.
func LoadPermissions(configDir string) *Permissions {
	p, err := LoadPermissionsStrict(configDir)
	if err != nil {
		return DefaultPermissions()
	}
	return p
}

// LoadPermissionsStrict is LoadPermissions for a gate decision: a missing file
// still yields the defaults, but any other read error, or a file that does not
// parse, is returned instead of being read as the defaults. A gate whose
// outcome depends on a configured passcode must refuse on that error rather
// than conclude that no passcode is set.
func LoadPermissionsStrict(configDir string) (*Permissions, error) {
	p, err := loadPermissionsRaw(configDir)
	if err == nil {
		p.applyExpiries(time.Now())
	}
	return p, err
}

func loadPermissionsRaw(configDir string) (*Permissions, error) {
	p := DefaultPermissions()
	data, err := os.ReadFile(filepath.Join(configDir, permissionsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read permissions: %w", err)
	}
	if err := decodePermissions(data, p); err != nil {
		return nil, fmt.Errorf("parse permissions: %w", err)
	}
	// Preserve the legacy isolated-browser grant while the Browser surface is
	// introduced separately. Its inherited deadline must follow Desktop too.
	var presence map[string]yaml.Node
	if err := yaml.Unmarshal(data, &presence); err != nil {
		return nil, fmt.Errorf("parse browser permission: %w", err)
	}
	if _, present := presence["browser"]; !present {
		p.BrowserInherited = true
		p.Browser = p.Desktop || p.SetupPosture != ""
	}
	p.syncInheritedBrowser()
	return p, nil
}

func (p *Permissions) syncInheritedBrowser() {
	if !p.BrowserInherited {
		return
	}
	if p.SetupPosture != "" {
		p.Browser = true
		delete(p.ExpiresAt, "browser")
		return
	}
	if !p.Desktop {
		p.Browser = false
		delete(p.ExpiresAt, "browser")
		return
	}
	if !p.Browser {
		return
	}
	if _, present := p.ExpiresAt["browser"]; !present {
		if deadline, ok := p.ExpiresAt["desktop"]; ok {
			p.ExpiresAt["browser"] = deadline
		}
	}
}

// decodePermissions preserves existing co-browse access when upgrading a file
// that predates Browser. An explicit browser value always wins, including false.
func decodePermissions(data []byte, p *Permissions) error {
	if err := yaml.Unmarshal(data, p); err != nil {
		return err
	}
	var legacy struct {
		Browser *bool `yaml:"browser"`
	}
	if err := yaml.Unmarshal(data, &legacy); err != nil {
		return err
	}
	if legacy.Browser == nil {
		// Existing setup-page and appliance nodes ran co-browse sessions
		// without Desktop. Keep that access when upgrading their files.
		p.Browser = p.Desktop || p.SetupPosture != ""
	}
	return nil
}

// SavePermissions writes permissions to the config directory. The file is
// written 0600 because it now carries the node passcode hash (a credential):
// even though bcrypt makes the hash non-reversible cheaply, there is no reason
// to leave it group/world-readable.
func SavePermissions(configDir string, p *Permissions) error {
	lock, err := lockPermissions(configDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	return savePermissions(configDir, p)
}

func savePermissions(configDir string, p *Permissions) error {
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	// Clear deadlines beside disabled flags even for older local UI writers.
	next := *p
	next.ExpiresAt = make(map[string]time.Time)
	for surface, flag := range p.expiringSurfaces() {
		if deadline, ok := p.ExpiresAt[surface]; ok && *flag {
			next.ExpiresAt[surface] = deadline
		}
	}
	next.syncInheritedBrowser()
	data, err := yaml.Marshal(&next)
	if err != nil {
		return fmt.Errorf("marshal permissions: %w", err)
	}

	// Write a temp file and rename it over the old one, so a concurrent reader
	// sees either the old or the new file, never a partly written one.
	tmp, err := os.CreateTemp(configDir, permissionsFile+".tmp-*")
	if err != nil {
		return fmt.Errorf("create permissions temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod permissions temp file: %w", err)
	}
	if err := keepOwner(tmp, filepath.Join(configDir, permissionsFile)); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write permissions: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync permissions: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close permissions temp file: %w", err)
	}
	return os.Rename(tmpName, filepath.Join(configDir, permissionsFile))
}

// SetPasscode hashes pin with bcrypt and stores it in PasscodeHash. An empty pin
// clears the passcode (HasPasscode becomes false), which — combined with the
// fail-closed VerifyPasscode — re-locks every sensitive surface. The caller is
// responsible for persisting via SavePermissions.
func (p *Permissions) SetPasscode(pin string) error {
	if strings.TrimSpace(pin) == "" {
		p.PasscodeHash = ""
		return nil
	}
	// Anti-resurrection guard + local-only master PIN (aceteam-ai/citadel-cli#796).
	// Once a master PIN is enrolled, writing a fresh bcrypt hash here would
	// re-create exactly the cheap offline brute-force target enrollment deleted,
	// and would let a platform push (APPLY_DEVICE_CONFIG.NodePasscode) set the
	// gate secret remotely — the master PIN is set LOCALLY only. So refuse any
	// non-empty set while a vault is enrolled; clearing (empty pin) stays
	// allowed (the enrollment path itself uses it to delete the legacy hash).
	if VaultConfigured != nil && VaultConfigured() {
		return fmt.Errorf("a node master PIN is enrolled; it is set locally only — use 'citadel passcode rotate' (the legacy/platform passcode path is disabled)")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pin), bcryptPasscodeCost)
	if err != nil {
		return fmt.Errorf("hash passcode: %w", err)
	}
	p.PasscodeHash = string(hash)
	return nil
}

// Master-PIN delegation hooks (aceteam-ai/citadel-cli#796).
//
// When a node migrates to the master PIN, the legacy bcrypt PasscodeHash is
// DELETED (a bcrypt hash cannot yield an encryption key, and leaving it behind
// re-introduces the cheap brute-force target the KDF exists to remove). If the
// gate readers still only consulted PasscodeHash, every gate would fail closed
// the moment a node enrolled — bricking remote access.
//
// The master vault lives under network.GetNodeConfigDir(), and this package is
// a widely-imported leaf that must NOT import network (which drags in the whole
// tailscale stack). So the gate is made vault-aware through these package-level
// hooks, wired once at startup in package cmd (which already imports network +
// nodevault). Every existing gate call site keeps calling VerifyPasscode /
// HasPasscode unchanged and transparently gets the master-PIN answer.
//
// Contract:
//   - VaultConfigured reports whether a master PIN is enrolled on this node.
//   - VaultVerify checks a PIN against the vault and returns (ok, handled).
//     handled==false means "no vault; use the legacy bcrypt path" so un-migrated
//     nodes behave exactly as before.
//   - When the hooks are nil (e.g. a binary that never wired them, or a unit
//     test), behavior falls back to the legacy bcrypt path — never a panic.
var (
	VaultConfigured func() bool
	VaultVerify     func(pin string) (ok bool, handled bool)
)

// HasPasscode reports whether a node passcode (legacy) OR a master PIN is set.
func (p *Permissions) HasPasscode() bool {
	if VaultConfigured != nil && VaultConfigured() {
		return true
	}
	return p.PasscodeHash != ""
}

// VerifyPasscode reports whether pin matches the node's access secret. When a
// master PIN is enrolled it delegates to the vault (rate-limited, lockout-gated,
// verify-by-unwrap); otherwise it verifies against the legacy bcrypt hash. It
// fails CLOSED: an unset secret or an empty pin returns false, so a sensitive
// surface that was enabled but never given a passcode stays locked rather than
// silently opening to anyone on the org mesh.
func (p *Permissions) VerifyPasscode(pin string) bool {
	if VaultVerify != nil {
		if ok, handled := VaultVerify(pin); handled {
			return ok
		}
	}
	return p.VerifyLegacyPasscode(pin)
}

// ErrPasscodeMismatch is CheckLegacyPasscode's result for an unset hash, an
// empty pin, or (with no limiter wired) a wrong pin.
var ErrPasscodeMismatch = errors.New("config: passcode does not match")

// PasscodeAttemptLimiter is the node-wide persisted attempt limiter applied to
// legacy bcrypt passcode checks (#1398). Attempt runs check unless a lockout is
// active, records the result, and returns nil only for a successful check. It is
// satisfied by *nodevault.Lockout, which applies the master-PIN vault's policy.
type PasscodeAttemptLimiter interface {
	Attempt(check func() bool) error
}

// LegacyPasscodeLockout returns the limiter for legacy passcode checks. Like
// VaultVerify it is a hook wired in package cmd, because the limiter's state
// lives under network.GetNodeConfigDir() and this leaf package must not import
// network. When nil (a unit test, or a binary that never wired it), legacy
// checks are unlimited, as before #1398.
var LegacyPasscodeLockout func() PasscodeAttemptLimiter

// PasscodeAttemptError reports an operational failure from a boolean passcode
// gate. Package cmd wires the typed unavailable check and static warning; this
// leaf package must not resolve node paths or print arbitrary error contents.
var PasscodeAttemptError func(error)

// VerifyLegacyPasscode checks pin against the legacy bcrypt passcode hash only,
// never the master-PIN hooks. It fails closed on an unset hash or empty pin, and
// is subject to the node-wide lockout when LegacyPasscodeLockout is wired.
func (p *Permissions) VerifyLegacyPasscode(pin string) bool {
	var lim PasscodeAttemptLimiter
	if LegacyPasscodeLockout != nil {
		lim = LegacyPasscodeLockout()
	}
	err := p.CheckLegacyPasscode(pin, lim)
	if err != nil && PasscodeAttemptError != nil {
		PasscodeAttemptError(err)
	}
	return err == nil
}

// CheckLegacyPasscode is VerifyLegacyPasscode with an explicit limiter and the
// reason preserved: nil on a match, ErrPasscodeMismatch for an unset hash or an
// empty pin (rejected before the limiter, so neither consumes a failure), and
// otherwise whatever lim.Attempt returns (for *nodevault.Lockout: ErrWrongPIN on
// a mismatch, *ErrLockedOut while locked out). A nil lim checks the hash
// directly with no accounting.
func (p *Permissions) CheckLegacyPasscode(pin string, lim PasscodeAttemptLimiter) error {
	if p.PasscodeHash == "" || pin == "" {
		return ErrPasscodeMismatch
	}
	hash := p.PasscodeHash
	compare := func() bool {
		return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pin)) == nil
	}
	if lim == nil {
		if compare() {
			return nil
		}
		return ErrPasscodeMismatch
	}
	return lim.Attempt(compare)
}

// IsSensitiveCategory reports whether a permission category is a passcode-gated
// sensitive remote-access surface. Kept as a package function so the gateway and
// listener paths agree on the set without duplicating the string literals.
//
// "shell" belongs here (citadel#763): internal/jobs/shell_command.go gates an
// enabled Shell handler on VerifyPasscode exactly like console/desktop/files,
// so this switch — the package's own stated authority for "what is
// sensitive" — must not disagree with that enforcement.
func IsSensitiveCategory(category string) bool {
	switch category {
	case "console", "desktop", "browser", "files", "shell":
		return true
	default:
		return false
	}
}
