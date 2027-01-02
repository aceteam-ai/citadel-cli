// internal/platform/cobrowse_session.go
//
// Multi-session interactive browser manager (issue #793). Where GetCobrowseManager()
// owns a SINGLE long-lived browser per node, this manager owns a MAP of concurrent,
// mutually isolated browser sessions -- each its own Chromium process, dedicated
// Xvfb virtual display, CDP debug port, and throwaway per-session profile directory.
//
// This is a deliberate SIBLING of CobrowseManager and MeetingBrowser, not a reuse of
// either: the singleton is single-session by design, and MeetingBrowser hard-requires
// an audio sink and deliberately preserves its profile across runs. This manager
// needs neither -- it launches a plain isolated session with a throwaway profile that
// is removed on stop. It reuses only the package-level, side-effect-free launch
// helpers (buildChromeArgs, startManagedXvfb, findFreeDebugPort, withDisplay,
// findChromium, waitForCDPReady, pickTarget) so there is no duplicated browser-launch
// logic.
//
// Live viewing and input forwarding (screencast + input bridge) are a SEPARATE issue
// (#794); this file builds only the session lifecycle. Status exposes debug_port and
// display so a viewer can attach later, and MarkAttached/MarkDetached flip the session
// state without any streaming transport here.
//
// A session's working profile dir is a private temp dir either way. Without a
// SessionProfile it is throwaway (removed on stop, fresh each time). With one
// (issue #795), the same temp dir is the DECRYPTED working copy of an encrypted,
// PIN-unlocked persistent profile: StartSessionWithProfile materializes the
// profile into it before launch and re-encrypts it on stop, so logins persist
// while only ciphertext lives at rest. The plaintext working copy is still just a
// temp dir, so the existing crash-sweep and teardown removal keep the guarantee
// that no plaintext profile is left behind.
//
// LockProfiles (cobrowse_lock_profiles.go, citadel-cli#2596) seals and stops
// every running persistent-profile session at once. Two rules bind any later
// suspend, resume or idle re-lock of a persistent profile (#1821, #1822):
//   - Reopening a suspended persistent-profile session needs a fresh human
//     unlock through the sealed unlock channel. It never uses a stored secret,
//     and never a plain payload pin once the platform stops sending one.
//   - The idle clock does not run while an unlock, grant or commit approval is
//     pending, so a human is never cut off in the middle of an unlock.
package platform

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/aceteam-ai/citadel-cli/internal/browserurl"
	"github.com/aceteam-ai/citadel-cli/internal/cdppipe"
	"github.com/aceteam-ai/citadel-cli/internal/effectguard"
	"github.com/gorilla/websocket"
)

// cobrowseSessionsDirName is the parent directory (under os.TempDir()) that holds
// every session's throwaway profile dir and pidfile. A single parent lets a fresh
// process sweep orphans left by a SIGKILLed / crashed predecessor (see sweep).
const cobrowseSessionsDirName = "citadel-cobrowse-sessions"

// EnvCobrowseMaxSessions overrides the cap on concurrent browser sessions. Each
// session is a full Chromium + Xvfb (hundreds of MB), so an unbounded StartSession
// is a resource-exhaustion risk; the cap fails a surplus StartSession loudly instead.
const EnvCobrowseMaxSessions = "CITADEL_COBROWSE_MAX_SESSIONS"

// defaultMaxCobrowseSessions is the concurrent-session cap when EnvCobrowseMaxSessions
// is unset.
const defaultMaxCobrowseSessions = 8

// sessionPidfileName is the per-session file recording the browser and Xvfb PIDs so a
// later process can reap them after a crash that skipped graceful teardown.
const sessionPidfileName = ".citadel-session-pids"

// CobrowseSessionState is the lifecycle state of one session, reported by status.
type CobrowseSessionState string

const (
	// SessionLaunching: the session slot is reserved and the browser is starting
	// (Xvfb + Chromium spawning, waiting for CDP). Observable because the slot is
	// registered before the launch completes.
	SessionLaunching CobrowseSessionState = "launching"
	// SessionRunning: the browser is up and its CDP endpoint is ready.
	SessionRunning CobrowseSessionState = "running"
	// SessionAttached: a viewer/human is attached to the session (set via
	// MarkAttached; the screencast + input bridge, issue #794, calls it).
	SessionAttached CobrowseSessionState = "attached"
	// SessionExited: the browser process terminated (crashed or was killed) while
	// the session was still tracked. Terminal; the session should be stopped/pruned.
	SessionExited CobrowseSessionState = "exited"
)

// CobrowseSessionStatus is the queryable state of one session.
type CobrowseSessionStatus struct {
	ID    string               `json:"id"`
	State CobrowseSessionState `json:"state"`
	URL   string               `json:"url,omitempty"`
	// Interstitial describes browser-owned sign-in UI, never website auth.
	Interstitial BrowserInterstitial `json:"interstitial,omitempty"`
	// Title is the page title after a navigate (bounded, control characters
	// stripped); empty for every other status.
	Title     string `json:"title,omitempty"`
	DebugPort int    `json:"debug_port,omitempty"`
	Profile   string `json:"profile,omitempty"`
	Display   string `json:"display,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	// Driver reports human only after explicit handoff. An attached viewer
	// without handoff observes while the agent continues to act.
	Driver CobrowseDriver `json:"driver,omitempty"`
	// Browser is the launched browser's kind ("chrome", "edge", "chromium").
	Browser string `json:"browser,omitempty"`
	// BrowserVersion is that browser's product and version as it reports
	// them ("Chrome/131.0.6778.85"), omitted when it could not be read.
	BrowserVersion string `json:"browser_version,omitempty"`
	// ActiveTarget and Targets list the open pages (tabs and popups); the URL
	// above is the active page's.
	ActiveTarget string           `json:"active_target,omitempty"`
	Targets      []CobrowseTarget `json:"targets,omitempty"`
	OpenTargets  int              `json:"open_targets,omitempty"`
	Features     []string         `json:"features,omitempty"`
	// Generation counts ownership changes (first launch is 1, each re-adopt adds 1).
	Generation uint64 `json:"generation,omitempty"`
	// Done and Effects are set only by scripted actions (click, type, key,
	// scroll): Done is false when the action hit its deadline or failed after
	// it may have acted, and Effects says what happened (citadel-cli#1663).
	Done    *bool          `json:"done,omitempty"`
	Effects *ActionEffects `json:"effects,omitempty"`
	// Scroll results describe the chosen scroll container, including a
	// non-scrollable target (moved=false, scrollTop=0).
	Moved     *bool    `json:"moved,omitempty"`
	ScrollTop *float64 `json:"scrollTop,omitempty"`
	// FileChooser is set while a page's file chooser is open and waiting: the
	// session intercepts the dialog (headless, it never renders) and reports
	// it so the file can be offered and set through set_file_input
	// (citadel-cli#1721). Cleared when that input is filled or the page
	// navigates.
	FileChooser *FileChooserPending `json:"file_chooser,omitempty"`
	// FileUploadPageFence names the page fence set_file_input enforces, so a
	// caller can detect it before calling; absent when the session has no
	// set_file_input (page-tracking sessions).
	FileUploadPageFence string `json:"file_upload_page_fence,omitempty"`
	// WriteSiteFence names the expected_site fence on type, select, key and
	// scroll (WriteSiteFenceV1). Every session reports it, tracked or not. A
	// caller must not rely on expected_site when status lacks it: an older node
	// ignores the field and acts on whatever page is loaded.
	WriteSiteFence string `json:"write_site_fence,omitempty"`
	// InputEdit names the type/key edit contract this node implements (type
	// with selector and clear, key with modifiers). A caller must not send
	// those fields to a node whose status lacks it: an older node ignores them
	// and would append instead of replace. Reported only by non-tracking
	// sessions, like FileUploadPageFence.
	InputEdit string `json:"input_edit,omitempty"`
	// BatchFill names the one-job batch fill contract (the fill action,
	// BatchFillV1). Every session reports it, tracked or not.
	BatchFill string `json:"batch_fill,omitempty"`
	// ConsoleCapture names the console_read contract (ConsoleCaptureV1).
	ConsoleCapture string `json:"console_capture,omitempty"`
	// Snapshot names the page snapshot contract (the snapshot action,
	// SnapshotV1). Every session reports it, tracked or not.
	Snapshot string `json:"snapshot,omitempty"`
	// FindText names the find by text contract (the find_text action,
	// FindTextV1). Every session reports it, tracked or not.
	FindText string `json:"find_text,omitempty"`
	// Egress is public_only for a filtered proxy, proxy_only for an effect
	// guard's routing proxy, and absent when the session has no proxy.
	Egress string `json:"egress,omitempty"`
	// PageText and PasswordField are page content signals for the platform's
	// login-wall detection (aceteam#13773). Set only by WithPageSignals on a
	// node-wide session's start and single-session status result; omitted on
	// any failure, handoff, refused page or tracking session. PageText is
	// never logged or stored.
	PageText             string `json:"page_text,omitempty"`
	PasswordField        *bool  `json:"password_field,omitempty"`
	PageTextDroppedNodes int    `json:"page_text_dropped_nodes,omitempty"`
	// FirstLoad is "pending" while the start URL has not yet replaced the
	// initial about:blank (StartSession returned before the browser's own
	// navigation committed). The first status read that sees another page
	// clears it. Nothing ever re-issues the navigation.
	FirstLoad string `json:"first_load,omitempty"`
	// PendingOrigin is the scheme and host of the start URL while FirstLoad is
	// pending. Never the path or query, which can hold a token.
	PendingOrigin string `json:"pending_origin,omitempty"`
	// Viewport and PageScroll are CSS pixel dimensions for a session whose
	// viewport was explicitly set. They are omitted if the page cannot be read.
	Viewport   *CobrowseDimensions `json:"viewport,omitempty"`
	PageScroll *CobrowseDimensions `json:"page_scroll,omitempty"`
	// ViewportControl lets older callers detect this node-side action contract.
	ViewportControl string `json:"viewport_control,omitempty"`
	// Device is the active page's device preset, DeviceDesktop when none.
	Device string `json:"device,omitempty"`
	// DevicePresets names the set_device and full_page contract (DevicePresetsV1).
	DevicePresets string `json:"device_presets,omitempty"`
	// EffectGuard is standby_v1 before server arming or held_effects_v1 after
	// interception covers the running browser.
	EffectGuard      string                    `json:"effect_guard,omitempty"`
	EffectApprovalID string                    `json:"effect_approval_id,omitempty"`
	EffectGuardArmed bool                      `json:"effect_guard_armed,omitempty"`
	EffectGuardGap   bool                      `json:"effect_guard_gap,omitempty"`
	HeldEffects      []effectguard.HeldRequest `json:"held_effects,omitempty"`
	// NetworkCapture names the network_read contract (NetworkCaptureV1). Only a
	// session with a running effect guard reports it.
	NetworkCapture string `json:"network_capture,omitempty"`
	// Throttle is the preset in force on the active page (ThrottleNone when
	// there is none), and NetworkThrottle names the set_throttle contract
	// (NetworkThrottleV1).
	Throttle        string `json:"throttle,omitempty"`
	NetworkThrottle string `json:"network_throttle,omitempty"`
}

// FirstLoadPending is the FirstLoad value while the start page has not landed.
const FirstLoadPending = "pending"

// urlOrigin returns scheme://host[:port] of raw, or "" when unparseable.
func urlOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func (s *cobrowseSession) setFirstLoadPending(startURL string) {
	s.mu.Lock()
	s.pendingOrigin = urlOrigin(startURL)
	s.firstLoadPending = true
	s.mu.Unlock()
}

func (s *cobrowseSession) clearFirstLoadPending() {
	s.mu.Lock()
	s.firstLoadPending, s.pendingOrigin = false, ""
	s.mu.Unlock()
}

// applyFirstLoad sets or clears the pending marker from the URL a status read
// found. An unknown (empty) URL leaves it pending.
func (s *cobrowseSession) applyFirstLoad(st *CobrowseSessionStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.firstLoadPending {
		return
	}
	if st.URL != "" && st.URL != "about:blank" {
		s.firstLoadPending, s.pendingOrigin = false, ""
		return
	}
	st.FirstLoad, st.PendingOrigin = FirstLoadPending, s.pendingOrigin
}

// cobrowseProc is the running-process bundle for one session: the browser and its
// Xvfb, their PIDs (for the crash-recovery pidfile), a channel closed when the
// browser exits, and a bounded teardown closure. Returned by launchCobrowseProc so
// the spawn is injectable in tests without launching a real browser.
type cobrowseProc struct {
	// debugPort is a TCP port, or a cdppipe handle for a pipe session (overPipe).
	debugPort int
	// closePipe ends the automation pipe; a no-op for a TCP launch.
	closePipe func()
	// browserID is the browser's per-launch CDP id, learned once the endpoint is up.
	browserID string
	display   string
	// browser is the launched browser's kind ("chrome", "edge", "chromium"),
	// reported in status so a user can see which installed browser was used.
	browser string
	// browserVersion is the browser's own product string from /json/version
	// ("Chrome/131.0.6778.85"), read once after launch; empty when unknown.
	browserVersion string
	browserPID     int
	xvfbPID        int
	// browserScope and xvfbScope name the transient systemd scopes the processes
	// run in (empty when launched directly); scopeUser says which manager owns them.
	browserScope, xvfbScope string
	scopeUser               bool
	// Container sessions (cobrowse_container.go): the full container id, its
	// per-session network, its StartedAt, the published control port, and the
	// host dir mounted at /profile (for mapping staged-file paths).
	containerID, containerNet, containerStart string
	containerCtrl                             int
	// containerStage is the host staging dir bound read-only into the container.
	containerStage string
	// exited is closed by the reaper when the browser process terminates, so status
	// can report SessionExited for a crashed session rather than a bare running=false.
	exited <-chan struct{}
	// A download watcher is required to keep Chrome's download path confined.
	// Its unexpected exit closes downloadFailed; normal stop closes downloadStopped.
	downloadFailed, downloadStopped <-chan struct{}
	downloads                       *sessionDownloadEvents
	// externalProtocolsBlocked is set only by a runner that launched the
	// browser with LaunchOptions.NoExternalProtocols in force.
	externalProtocolsBlocked bool
	// stop kills the browser then the Xvfb (bounded waits) and is safe to call once.
	stop func() error
}

// launchCobrowseProc launches an isolated headless browser on a fresh dedicated
// virtual display with the given throwaway profile dir. It is a package var so tests
// can substitute a deterministic fake (mirroring portOwnerLookup / pidKiller). It
// blocks until CDP is ready so the returned session is immediately drivable.
// Display allocation is serialized inside startManagedXvfb, so concurrent launches
// never collide on one virtual display.
var launchCobrowseProc = defaultLaunchCobrowseProc

// SetLaunchOptions sets the launch options for this manager's future
// sessions. Local mode sets a guarding proxy and quiet mode.
func (m *CobrowseSessionManager) SetLaunchOptions(lo LaunchOptions) {
	m.mu.Lock()
	m.launchOpts = lo
	m.mu.Unlock()
}

// CobrowseSessionManager owns the map of concurrent, isolated browser sessions. Safe
// for concurrent use.
type CobrowseSessionManager struct {
	mu       sync.Mutex
	sessions map[string]*cobrowseSession
	// recoveryDone holds recovery handles whose browser exit and cleanup were
	// confirmed, by whichever stop path ran it, so the journal can terminalize
	// a record after the session left the map. In memory only: a restart loses
	// it and the record stays unknown (never falsely stopped).
	recoveryDone map[string]struct{}
	// recoveryHeld holds recovery sessions a shutdown path took out of the map
	// and has not resolved yet (or deliberately left running for re-adoption).
	// A concurrent stop treats them as present and unconfirmed, never stopped.
	recoveryHeld map[string]*cobrowseSession
	maxSessions  int
	baseDir      string
	sweepOnce    sync.Once
	launchOpts   LaunchOptions
	// trackTargets, targetPolicy and targetEvent are set by
	// EnableTargetTracking for newly created sessions.
	trackTargets bool
	targetPolicy TargetPolicy
	targetEvent  TargetEventFunc
	// localMode is set by EnableLocalMode, and never on the node-wide manager.
	localMode bool
	// filesAllowed is the live Files permission for the viewer's human file
	// attach (SetFilesAllowed). Nil denies, so a manager nobody wired never lets
	// a viewer attach (local mode is one).
	filesAllowed func() bool
	// egressRequired is this manager's public-only source (SetEgressRequired).
	// Nil falls back to the node source for the node-wide manager only.
	egressRequired func() bool
	// useResolver is set on the process-wide manager only, so its registry
	// follows registryDirResolver; other managers keep a sibling of baseDir.
	useResolver bool
	// egressSweepStop ends the running unguarded-session sweep
	// (startEgressSweep); nil when none runs. egressSweepDone closes when that
	// goroutine has actually returned, so stopEgressSweep can join it before a
	// caller restores state or exits. Both guarded by mu.
	egressSweepStop chan struct{}
	egressSweepDone chan struct{}
}

// SessionProfile is an encrypted, PIN-unlocked persistent profile bound to one
// session (issue #795). It is satisfied structurally by internal/cobrowseprofile's
// Handle; declaring it as an interface here keeps platform free of a nodevault /
// network import (network imports platform, so a back-import would cycle). The
// caller unlocks the profile with the PIN BEFORE StartSessionWithProfile and hands
// over ownership; the manager guarantees Close eventually runs on every path.
//
//   - Materialize decrypts the stored profile into the session's private working
//     dir (already created 0700, empty) before the browser launches; first use
//     leaves it empty for a fresh profile. It must fail closed.
//   - Persist re-encrypts that working dir back to the store. The manager calls it
//     ONLY after the browser actually ran, so a failed launch never overwrites a
//     good profile with an empty dir.
//   - Close zeroes the unlocked key material and releases the profile's
//     single-session lock. Idempotent.
type SessionProfile interface {
	Materialize(dir string) error
	Persist(dir string) error
	Close() error
}

// cobrowseSession is one isolated browser session. Its own mutex guards proc/state so
// a status/stop of a sibling never blocks on this session's launch or CDP wait.
type cobrowseSession struct {
	// actionMu serializes dispatched assertions without changing viewer control.
	actionMu sync.Mutex
	// replay is bounded, in-memory action-result state for this session only.
	replayMu    sync.Mutex
	replay      map[string]*cobrowseActionResult
	replayOrder []string
	id          string
	profile     string
	startedAt   time.Time
	// egress records the proxy mode (set once at launch, guarded by mu).
	egress           string
	effectStandby    bool
	effectApprovalID string
	effectProxy      *browserurl.EgressGuard
	effectWanted     bool
	downloadDeny     bool
	quietLaunch      bool
	// noExternalProtocols records a launch with LaunchOptions.NoExternalProtocols.
	noExternalProtocols bool
	effectSites         map[string]struct{}
	effectWatcher       *effectWatcher
	effectGap           bool
	effectGapReason     string
	effectActionUntil   time.Time
	effectApproval      string
	effectHumanUntil    time.Time
	// workDir is where the browser profile working copy lives: profile itself
	// for host runners, <profile>/profile for a container session. Guarded by mu;
	// empty means profile.
	workDir string

	// encProfile is the encrypted persistent profile for this session, or nil for a
	// throwaway session. When set, teardown persists (only if the browser ran) and
	// closes it on legacy teardown; recovery retains it until cleanup can finish.
	encProfile SessionProfile

	// Recovery cleanup keeps custody through retryable persistence/removal
	// failures. These stages are protected by teardownMu, not execution authority.
	recoveryStopped   bool
	recoveryPersisted bool
	recoveryClosed    bool
	// launchFailed marks a recovery session kept after a failed launch whose
	// cleanup could not yet be confirmed; a custody stop retries that check.
	launchFailed bool
	teardownMu   sync.Mutex
	mu           sync.Mutex
	state        CobrowseSessionState
	proc         *cobrowseProc
	// lastURL is the last page URL a probe read; status falls back to it when
	// the DevTools endpoint is slow (citadel-cli#1663).
	lastURL string
	// lastActionAt is when the agent last ran an action on this session,
	// guarded by mu (citadel-cli#1631). Human-viewer paths never set it.
	lastActionAt time.Time
	// firstLoadPending marks a start URL whose navigation had not committed
	// when StartSession returned; pendingOrigin is its origin only.
	firstLoadPending bool
	pendingOrigin    string
	// emulation is the viewport or device override held by viewportConn on the
	// page emulationTarget, all guarded by mu.
	emulation       emulation
	emulationTarget string
	viewportConn    *cdpConn
	viewportCancel  context.CancelFunc
	// emulationMu serializes CDP calls on viewportConn. Taken before mu.
	emulationMu sync.Mutex
	// throttle holds the network throttle in force, nil when there is none.
	throttle *throttleConn
	// explicitHandoff blocks agent actions and enables viewer input until
	// resume, even if the viewer temporarily disconnects.
	explicitHandoff bool
	// handoffTrace is opt-in, session-local metadata. No job enables it yet.
	handoffTrace *handoffTrace
	// recordingDriver is revoked under mu on handoff or any viewer input.
	recordingDriver *RecordingDriverLease
	// recordingClosed stays set once teardown begins, including a recovery stop
	// whose process or profile cleanup needs a later retry.
	recordingClosed bool
	// persistent marks a session launched with an encrypted profile. A
	// re-adopted one has lost its unlocked key, so teardown cannot re-seal it.
	persistent bool
	// regDir is the registry dir holding this session's record.
	regDir     string
	generation uint64
	pendingEnd *EndedSession
	// tracking is set at creation or restored from the registry: pages are
	// followed and status lists them. expectTarget is the page a call was
	// checked against (see ExpectTarget).
	tracking     bool
	policy       TargetPolicy
	expectTarget string
	formWorld    formSnapshotWorld
	// signalsWorld is the page-signals read's cached isolated world.
	signalsWorld formSnapshotWorld

	// stageMu serializes writes into the staging dir (count check and create).
	stageMu     sync.Mutex
	stageClosed bool
	// attachMu serializes the human's viewer attaches (check, dispatch, clear).
	attachMu sync.Mutex
	// chooser is the pending file chooser, guarded by mu; watchStop ends the
	// chooser watcher (closed once through watchOnce). chooserGen is the
	// session-wide chooser generation: each recorded chooser gets the next
	// value as its chooser id (citadel-cli#1738 S3). watchTarget is the page
	// the tracked watcher's current connection is attached to; an event from
	// any other target is dropped.
	chooser     *FileChooserPending
	chooserGen  uint64
	watchTarget string
	watchStop   chan struct{}
	watchOnce   sync.Once
	// watchStopped makes a start after any stop a no-op.
	watchStopped bool
	// console holds the captured console entries, in memory only.
	console consoleRing
}

var (
	cobrowseSessionManager     *CobrowseSessionManager
	cobrowseSessionManagerOnce sync.Once
)

// GetCobrowseSessionManager returns the process-wide multi-session manager singleton,
// mirroring GetCobrowseManager(). Sessions persist across jobs in this one manager.
func GetCobrowseSessionManager() *CobrowseSessionManager {
	cobrowseSessionManagerOnce.Do(func() {
		cobrowseSessionManager = newNodeCobrowseSessionManager(
			defaultCobrowseSessionsBaseDir(),
			resolveMaxCobrowseSessions(),
		)
	})
	return cobrowseSessionManager
}

// newNodeCobrowseSessionManager builds the node-wide manager. Split out so tests
// check the real configuration without touching the singleton.
func newNodeCobrowseSessionManager(baseDir string, maxSessions int) *CobrowseSessionManager {
	m := newCobrowseSessionManager(baseDir, maxSessions)
	m.useResolver = true
	m.EnableTargetTracking(browserurl.NewURLPolicy(browserurl.DefaultResolver, nil), nil)
	return m
}

// NewCobrowseSessionManager returns an isolated manager (not the process-wide
// singleton) rooted at baseDir with its own session cap. Local mode
// (internal/localcobrowse) uses it so its stricter cap does not depend on
// EnvCobrowseMaxSessions.
func NewCobrowseSessionManager(baseDir string, maxSessions int) *CobrowseSessionManager {
	return newCobrowseSessionManager(baseDir, maxSessions)
}

// DefaultCobrowseSessionsBaseDir is the per-OS parent of session working dirs.
func DefaultCobrowseSessionsBaseDir() string { return defaultCobrowseSessionsBaseDir() }

// newCobrowseSessionManager constructs a manager rooted at baseDir with the given
// cap. Split out so tests get an isolated manager (own temp baseDir) instead of
// mutating the process-wide singleton and clobbering the operator's real sessions.
func newCobrowseSessionManager(baseDir string, maxSessions int) *CobrowseSessionManager {
	if maxSessions <= 0 {
		maxSessions = defaultMaxCobrowseSessions
	}
	return &CobrowseSessionManager{
		sessions:    make(map[string]*cobrowseSession),
		maxSessions: maxSessions,
		baseDir:     baseDir,
	}
}

// resolveMaxCobrowseSessions reads EnvCobrowseMaxSessions, falling back to the default
// when unset or not a positive integer.
func resolveMaxCobrowseSessions() int {
	if n := configuredBrowserSlots.Load(); n > 0 && os.Getenv(EnvCobrowseMaxSessions) == "" {
		return int(n)
	}
	if v := strings.TrimSpace(os.Getenv(EnvCobrowseMaxSessions)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return defaultMaxCobrowseSessions
}

// configuredBrowserSlots is the shared concurrent-session count from device
// config (0 = unset). EnvCobrowseMaxSessions still wins when set.
var configuredBrowserSlots atomic.Int32

// SetBrowserSlots applies the node's shared slot count to the node-wide
// co-browse manager, whether or not it has been created yet.
func SetBrowserSlots(n int) {
	if n <= 0 || n > 64 {
		return
	}
	configuredBrowserSlots.Store(int32(n))
	if os.Getenv(EnvCobrowseMaxSessions) != "" || cobrowseSessionManager == nil {
		return
	}
	m := cobrowseSessionManager
	m.mu.Lock()
	m.maxSessions = n
	m.mu.Unlock()
}

// newSessionID returns a short random hex session handle.
func newSessionID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fall back to a time-based id; collision is astronomically unlikely and a
		// duplicate would only reuse a dir, not corrupt another live session.
		return fmt.Sprintf("cb-%d", time.Now().UnixNano())
	}
	return "cb-" + hex.EncodeToString(b[:])
}

// StartSession launches a new isolated browser session and returns its handle. It
// blocks until the browser's CDP endpoint is ready (like the sibling launchers), then
// reports the running session. The session is registered as SessionLaunching before
// the launch so it is observable and reapable mid-launch by StopAll on shutdown.
func (m *CobrowseSessionManager) StartSession(startURL string) (CobrowseSessionStatus, error) {
	return m.StartSessionWithProfile(startURL, nil)
}

// StartSessionWithProfile is StartSession with an optional encrypted persistent
// profile (issue #795). When profile is nil it is exactly StartSession: a throwaway
// working dir removed on stop. When non-nil, the caller has already unlocked the
// profile with the PIN; the working dir is materialized from it before launch and
// re-encrypted on stop. Ownership of profile transfers to the manager: Close is
// guaranteed to run on every exit path here (failed launch, stopped-during-launch)
// and on teardown, so neither the unlocked key nor the profile's single-session
// lock can leak — a missed Close is structurally impossible because every cleanup
// path routes through teardown().
func (m *CobrowseSessionManager) StartSessionWithProfile(startURL string, profile SessionProfile) (status CobrowseSessionStatus, err error) {
	return m.startSession(newSessionID(), startURL, profile)
}

// StartSessionWithEffectGuard opts one node session into request interception.
// The page is not opened until the proxy route and browser watcher are armed.
func (m *CobrowseSessionManager) StartSessionWithEffectGuard(startURL string, profile SessionProfile, grantedSites map[string]struct{}) (CobrowseSessionStatus, error) {
	if profile != nil {
		_ = profile.Close()
		return CobrowseSessionStatus{}, notLaunched(errors.New("effect guard v1 requires a fresh browser profile"))
	}
	if len(grantedSites) == 0 {
		return CobrowseSessionStatus{}, notLaunched(errors.New("effect guard requires at least one granted site"))
	}
	sites := make(map[string]struct{}, len(grantedSites))
	for site := range grantedSites {
		sites[site] = struct{}{}
	}
	return m.startSessionWithEffect(newSessionID(), startURL, nil, sites)
}

// StartSessionWithViewport starts a session and applies the requested CSS pixel
// viewport before returning it. A failed resize stops the new session.
func (m *CobrowseSessionManager) StartSessionWithViewport(startURL string, profile SessionProfile, width, height int) (CobrowseSessionStatus, error) {
	if err := ValidateCobrowseViewport(width, height); err != nil {
		if profile != nil {
			_ = profile.Close()
		}
		return CobrowseSessionStatus{}, notLaunched(err)
	}
	st, err := m.startSession(newSessionID(), startURL, profile)
	if err != nil {
		return CobrowseSessionStatus{}, err
	}
	st, err = m.SetViewport(st.ID, width, height)
	if err != nil {
		_ = m.Stop(st.ID)
		return CobrowseSessionStatus{}, err
	}
	return st, nil
}

// NewCobrowseSessionID returns a fresh session id in the manager's format. A
// caller that must hand out an id before the browser exists (local mode's
// locked persistent-profile session) reserves one here and passes it to
// StartSessionWithID once the profile is unlocked.
func NewCobrowseSessionID() string { return newSessionID() }

// reservedSessionIDPattern is the shape newSessionID produces.
var reservedSessionIDPattern = regexp.MustCompile(`^cb-[0-9a-f]{16}$`)

// StartSessionWithID is StartSessionWithProfile under a caller-reserved id from
// NewCobrowseSessionID. An id of any other shape, or one already in use, is
// refused (and the profile Closed), so a caller cannot name a directory.
func (m *CobrowseSessionManager) StartSessionWithID(id, startURL string, profile SessionProfile) (CobrowseSessionStatus, error) {
	if !reservedSessionIDPattern.MatchString(id) {
		if profile != nil {
			_ = profile.Close()
		}
		return CobrowseSessionStatus{}, fmt.Errorf("invalid co-browse session id %q", id)
	}
	return m.startSession(id, startURL, profile)
}

// StartRecoverySessionWithID consumes a pre-journaled recovery handle. Its
// 128-bit identity is distinct from local mode's reserved session ID format.
// Both paths share the same duplicate and profile-custody checks below.
func (m *CobrowseSessionManager) StartRecoverySessionWithID(id, startURL string, profile SessionProfile) (CobrowseSessionStatus, error) {
	if !recoveryScopedID(id) {
		if profile != nil {
			_ = profile.Close()
		}
		return CobrowseSessionStatus{}, notLaunched(fmt.Errorf("invalid preassigned browser session ID"))
	}
	return m.startSession(id, startURL, profile)
}

// StartRecoverySessionWithViewport keeps the pre-journaled session identity
// while applying a requested viewport before reporting a running session.
func (m *CobrowseSessionManager) StartRecoverySessionWithViewport(id, startURL string, profile SessionProfile, width, height int) (CobrowseSessionStatus, error) {
	if err := ValidateCobrowseViewport(width, height); err != nil {
		if profile != nil {
			_ = profile.Close()
		}
		return CobrowseSessionStatus{}, notLaunched(err)
	}
	st, err := m.StartRecoverySessionWithID(id, startURL, profile)
	if err != nil {
		return CobrowseSessionStatus{}, err
	}
	st, err = m.SetViewport(st.ID, width, height)
	if err != nil {
		_, _ = m.StopRecoverySession(st.ID)
		return CobrowseSessionStatus{}, err
	}
	return st, nil
}

// recoveryScopedID reports whether id is a pre-journaled recovery handle
// ("cb-" plus 32 lowercase hex). Such a session is stopped only under recovery
// custody, whichever path asks for the stop.
func recoveryScopedID(id string) bool {
	raw, err := hex.DecodeString(strings.TrimPrefix(id, "cb-"))
	return len(id) == 35 && strings.HasPrefix(id, "cb-") && err == nil && len(raw) == 16 && strings.ToLower(id) == id
}

// ErrSessionNotLaunched marks a start refused before a session slot was taken,
// so no browser process can exist for it. Recovery maps it to a failed (not
// attempted) launch; any other start error may have left a process behind.
var ErrSessionNotLaunched = errors.New("co-browse session was not launched")

type notLaunchedError struct{ err error }

func (e notLaunchedError) Error() string   { return e.err.Error() }
func (e notLaunchedError) Unwrap() []error { return []error{e.err, ErrSessionNotLaunched} }

func notLaunched(err error) error { return notLaunchedError{err} }

func (m *CobrowseSessionManager) startSession(id, startURL string, profile SessionProfile) (status CobrowseSessionStatus, err error) {
	return m.startSessionWithEffect(id, startURL, profile, nil)
}

func (m *CobrowseSessionManager) startSessionWithEffect(id, startURL string, profile SessionProfile, effectSites map[string]struct{}) (status CobrowseSessionStatus, err error) {
	return m.startSessionWithOptions(id, startURL, profile, effectSites, false, false)
}

// StartSessionWithEffectStandby starts behind a session proxy without granting
// any site or skipping any action approval. It requires host proof and starts
// with download denial and quiet networking so a later arm needs no relaunch.
func (m *CobrowseSessionManager) StartSessionWithEffectStandby(startURL string, profile SessionProfile, downloadDeny bool, width, height int) (CobrowseSessionStatus, error) {
	if width != 0 || height != 0 {
		if err := ValidateCobrowseViewport(width, height); err != nil {
			if profile != nil {
				_ = profile.Close()
			}
			return CobrowseSessionStatus{}, notLaunched(err)
		}
	}
	st, err := m.startSessionWithOptions(newSessionID(), startURL, profile, nil, downloadDeny, true)
	if err != nil || (width == 0 && height == 0) {
		return st, err
	}
	st, err = m.SetViewport(st.ID, width, height)
	if err != nil {
		_ = m.Stop(st.ID)
	}
	return st, err
}

// StartSessionWithDownloadDeny arms Chrome's deny policy before the session is
// visible. The existing start paths retain their download behavior.
func (m *CobrowseSessionManager) StartSessionWithDownloadDeny(startURL string, profile SessionProfile, effectSites map[string]struct{}, width, height int) (CobrowseSessionStatus, error) {
	if effectSites != nil && profile != nil {
		_ = profile.Close()
		return CobrowseSessionStatus{}, notLaunched(errors.New("effect guard requires a fresh browser profile"))
	}
	if width != 0 || height != 0 {
		if err := ValidateCobrowseViewport(width, height); err != nil {
			if profile != nil {
				_ = profile.Close()
			}
			return CobrowseSessionStatus{}, notLaunched(err)
		}
	}
	st, err := m.startSessionWithOptions(newSessionID(), startURL, profile, effectSites, true, false)
	if err != nil || (width == 0 && height == 0) {
		return st, err
	}
	st, err = m.SetViewport(st.ID, width, height)
	if err != nil {
		_ = m.Stop(st.ID)
	}
	return st, err
}

func (m *CobrowseSessionManager) startSessionWithOptions(id, startURL string, profile SessionProfile, effectSites map[string]struct{}, downloadDeny, effectStandby bool) (status CobrowseSessionStatus, err error) {
	if (effectSites != nil || effectStandby) && !externalProtocolLaunchProven() {
		if profile != nil {
			_ = profile.Close()
		}
		return CobrowseSessionStatus{}, notLaunched(ErrExternalProtocolProofRequired)
	}
	// Interception cannot hold a browser download. Deny it at the browser
	// policy before any page is opened and retain the watcher for its lifetime.
	downloadDeny = downloadDeny || effectSites != nil || effectStandby
	if err := ValidateCobrowseURL(startURL); err != nil {
		if profile != nil {
			profile.Close()
		}
		return CobrowseSessionStatus{}, notLaunched(err)
	}
	if err := checkEffectStartURL(startURL, effectSites); err != nil {
		if profile != nil {
			_ = profile.Close()
		}
		return CobrowseSessionStatus{}, notLaunched(err)
	}
	m.mu.Lock()
	tracking, policy := m.trackTargets, m.targetPolicy
	m.mu.Unlock()
	if tracking && policy != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		checkedURL := startURL
		if strings.TrimSpace(checkedURL) == "" {
			checkedURL = "about:blank"
		}
		err := policy(ctx, checkedURL)
		cancel()
		if err != nil {
			if profile != nil {
				_ = profile.Close()
			}
			return CobrowseSessionStatus{}, notLaunched(err)
		}
	}
	// Reap orphans from a prior crashed process before the first launch of this one.
	m.sweepOnce.Do(m.sweep)

	m.mu.Lock()
	_, held := m.recoveryHeld[id]
	if _, exists := m.sessions[id]; exists || held {
		m.mu.Unlock()
		if profile != nil {
			_ = profile.Close()
		}
		// Deliberately not ErrSessionNotLaunched: a browser already holds this
		// handle, so recovery must keep custody of it rather than fail the job.
		return CobrowseSessionStatus{}, fmt.Errorf("browser session ID already exists")
	}
	if len(m.sessions) >= m.maxSessions {
		max := m.maxSessions
		m.mu.Unlock()
		// The caller handed us the profile; Close it since we are not taking it.
		if profile != nil {
			_ = profile.Close()
		}
		return CobrowseSessionStatus{}, notLaunched(fmt.Errorf(
			"too many co-browse sessions (%d running); stop one first or raise %s",
			max, EnvCobrowseMaxSessions))
	}

	s := &cobrowseSession{
		id:            id,
		profile:       filepath.Join(m.baseDir, id),
		startedAt:     time.Now(),
		state:         SessionLaunching,
		encProfile:    profile,
		regDir:        m.sessionRegDir(),
		generation:    1,
		tracking:      m.trackTargets,
		policy:        m.targetPolicy,
		effectWanted:  effectSites != nil,
		effectStandby: effectStandby,
		effectSites:   effectSites,
		downloadDeny:  downloadDeny,
	}
	m.sessions[id] = s
	// A new session under a handle voids any earlier confirmed-stop evidence
	// for it: that evidence describes a previous browser, not this one.
	delete(m.recoveryDone, id)
	m.mu.Unlock()

	proc, err := m.launch(s, startURL)
	if err != nil {
		// Failed launch: drop the reserved slot and tear the session down. teardown
		// removes the working dir and Closes the profile (no Persist, since proc is
		// nil), so a launch that never produced a browser leaks neither a slot, a
		// dir, nor an unlocked key.
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
		_ = s.teardown()
		if recoveryScopedID(id) {
			m.settleFailedRecoveryLaunch(s)
		}
		return CobrowseSessionStatus{}, err
	}
	if err := m.stopIfUnguarded(s); err != nil {
		return CobrowseSessionStatus{}, err
	}

	// A concurrent Stop/StopAll (e.g. node shutdown mid-launch) may have removed this
	// session from the map while the browser was still starting. teardown() then saw
	// proc==nil and only removed the profile dir (and Closed the profile), so the
	// browser we just finished launching is owned by nobody -- not the map, not a
	// pidfile. Re-check under the lock: if the slot is gone, tear down the fresh
	// browser ourselves so it does not orphan across shutdown. Close on the profile
	// is idempotent, so a double Close across the two teardowns is safe.
	m.mu.Lock()
	if m.sessions[id] != s {
		m.mu.Unlock()
		s.stopChooserWatch()
		_ = proc.stop()
		// Do NOT persist here: the session was torn down mid-launch, the concurrent
		// teardown may already have removed the working dir, and sealing an empty or
		// vanishing dir would overwrite a good profile with nothing. Just Close
		// (idempotent — the concurrent teardown already Closed it) and remove the dir.
		if profile != nil {
			_ = profile.Close()
		}
		_ = os.RemoveAll(s.profile)
		deleteLiveRecordGeneration(s.regDir, id, s.generation)
		return CobrowseSessionStatus{}, fmt.Errorf("session %s was stopped during launch", id)
	}
	m.mu.Unlock()

	guarded := s.egressGuarded()
	navigatePending := false
	if (guarded || s.downloadDeny) && startURL != "" && !strings.EqualFold(startURL, "about:blank") {
		// The browser launched on about:blank. The route check and download
		// policy are complete before requesting the start URL exactly once.
		nctx, ncancel := context.WithTimeout(context.Background(), egressFirstNavigateWait)
		err := egressFirstNavigate(nctx, s, startURL)
		ncancel()
		if errors.Is(err, errFirstLoadPending) {
			// The request is out and may be single use: keep the session.
			navigatePending = true
		} else if err != nil {
			_ = m.Stop(id)
			if guarded {
				return CobrowseSessionStatus{}, fmt.Errorf("guarded session could not open its start page: %w", err)
			}
			return CobrowseSessionStatus{}, fmt.Errorf("download-deny session could not open its start page: %w", err)
		}
	}

	st := s.status()
	if startURL != "" && !strings.EqualFold(startURL, "about:blank") {
		// Wait for the launch URL (including redirects) to settle, then report
		// where the page ended up, as Navigate does. Best effort: a page that
		// cannot be read leaves the plain status.
		// Bounded: pinning and the settle share this one context (settleLaunch
		// derives from it), so start-up never waits longer than the settle
		// window plus the report reserve, in total.
		pctx, pcancel := context.WithTimeout(context.Background(), navigateSettleWindow+cobrowseReportReserve)
		defer pcancel()
		// Pending is marked up front, independent of whether the page can be
		// pinned: a cold tracked browser may have no page target yet, and
		// that must not read as a loaded start page. A status read clears it
		// once it observes a committed, non-blank URL.
		s.setFirstLoadPending(startURL)
		st.FirstLoad, st.PendingOrigin = FirstLoadPending, urlOrigin(startURL)
		if navigatePending {
			// The navigate wait already used the start-up time a slow page gets.
			return withBrowserInterstitial(st), nil
		}
		if p, perr := s.pinActionCtx(pctx); perr == nil {
			// The browser opens on about:blank, which already reads
			// "complete", before the launch URL commits. Wait for the page to
			// leave it (bounded by the settle window) and report whatever is
			// current. Never re-navigate: the launch URL may be single-use
			// (magic link, OAuth code) and must be requested exactly once
			// (citadel-cli#1694). If the page is still about:blank, the
			// browser's own navigation has not committed (a cold Edge start
			// can outlast the window, citadel-cli#1714): report the first
			// load as pending instead of a blank page as loaded.
			ps := settleLaunch(pctx, p)
			if ps.URL != "" {
				st.URL = ps.URL
			}
			st.Title = ps.Title
			if ps.URL != "" && ps.URL != "about:blank" {
				s.clearFirstLoadPending()
				st.FirstLoad, st.PendingOrigin = "", ""
			}
		}
	}
	return withBrowserInterstitial(st), nil
}

// launch creates the session's profile dir, spawns the browser via the (injectable)
// launcher, records the PIDs for crash recovery, and flips the session to running.
// Returns the running proc so the caller can tear it down if the session was stopped
// during launch.
func (m *CobrowseSessionManager) launch(s *cobrowseSession, startURL string) (*cobrowseProc, error) {
	// A runner that needs a trusted, private parent (Windows: owner-only DACL)
	// refuses here before any profile data is written beneath it.
	if err := activeBrowserRunner.PrepareBaseDir(m.baseDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(s.profile, 0o700); err != nil {
		return nil, fmt.Errorf("create session profile dir: %w", err)
	}
	// Public-only is read live per session start (citadel-cli#1867 C4b) and is
	// decided before the container choice: a guarded session runs on the host,
	// and the chooser is not consulted at all, because consulting it first can
	// pull an image the guarded session will never use (citadel-cli#1894).
	// A saved profile runs on the host too: a container publishes the
	// automation port on loopback, open to every local process. Local mode
	// gets the pipe for the same reason (citadel-cli#1584).
	localMode := m.LocalMode()
	s.mu.Lock()
	pipe := pipeRequiredFor(s.encProfile != nil, localMode)
	s.mu.Unlock()
	nodePublicOnly := m.egressRequiredNow()
	guardNeeded := nodePublicOnly || s.effectWanted || s.effectStandby
	// A container session mounts only <session>/profile, so the profile working
	// copy lives there; everything else stays out of the container's reach.
	useContainer := false
	workDir := s.profile
	if ch, ok := activeBrowserRunner.(containerChooser); ok {
		if guardNeeded {
			// The note only matters where a container runtime could have been
			// chosen: a local-mode manager or a node without a configured
			// container runner never pulls, so the note would be noise.
			if m.useResolver && containerRuntimeConfigured() {
				egressContainerNote.Do(func() {
					log.Printf("[cobrowse] public-only sessions run on the host browser behind the egress guard, not in the browser-runtime container")
				})
			}
		} else if !s.downloadDeny && !pipe && ch.useContainer(m.useResolver) {
			useContainer = true
			workDir = filepath.Join(s.profile, containerProfileSubdir)
			if err := os.MkdirAll(workDir, 0o700); err != nil {
				return nil, fmt.Errorf("create container profile dir: %w", err)
			}
		}
	}
	s.mu.Lock()
	s.workDir = workDir
	s.mu.Unlock()
	// Local mode (page tracking) has no upload path and is left alone.
	if !s.tracking {
		if _, err := s.ensureStagingDir(); err != nil {
			return nil, err
		}
	}
	// For a persistent session, decrypt the stored profile into the (private, 0700)
	// working dir BEFORE launching the browser, so the browser opens with the saved
	// logins. Fails closed: a materialize error (e.g. tampered/corrupt store) aborts
	// the launch rather than starting with a partial profile. Read encProfile under
	// s.mu: a concurrent teardown (StopAll mid-launch) nils it under the same lock.
	s.mu.Lock()
	enc := s.encProfile
	s.mu.Unlock()
	if enc != nil {
		// Mark the dir before any plaintext lands in it, so an interrupted
		// session can be traced to its profile and cleaned up.
		if err := writeProfileMarker(s.profile, enc); err != nil {
			return nil, fmt.Errorf("mark encrypted profile working dir: %w", err)
		}
		if err := enc.Materialize(workDir); err != nil {
			return nil, fmt.Errorf("materialize encrypted profile: %w", err)
		}
	}
	m.mu.Lock()
	lo := m.launchOpts
	tpolicy, tevent := m.targetPolicy, m.targetEvent
	m.mu.Unlock()
	localGuard := lo.EgressGuard
	if localGuard != nil && (guardNeeded || lo.ProxyServer != localGuard.ProxyURL()) {
		return nil, errors.New("local browser guard must match its configured proxy")
	}
	// A download-deny policy lives on this worker's CDP connection, and a pipe
	// browser cannot outlive the process holding the other end. Keep the
	// browser in the worker's control group so every exit path stops it.
	lo.Detach = m.useResolver && detachedWorker.Load() && !s.downloadDeny && !pipe
	lo.UseContainer = useContainer
	lo.Pipe = pipe
	lo.DownloadDeny = s.downloadDeny
	var guard *browserurl.EgressGuard
	if guardNeeded {
		g, err := startEgressForLaunch(s.id, &lo, s.effectWanted, nodePublicOnly)
		if err != nil {
			return nil, err
		}
		guard = g
	}
	// Standby sessions may arm interception later. These launch-only flags
	// must already be active before the first page can load.
	lo.Quiet = lo.Quiet || s.effectStandby
	// Linux requires the refusing launchers before an effect-guard page loads.
	// Windows uses its separately proven headless browser launch path.
	lo.NoExternalProtocols = lo.NoExternalProtocols || (hostBlocksExternalProtocols && (s.effectWanted || s.effectStandby))
	// Guarded and download-deny browsers open on about:blank. The launcher
	// arms their policies before the start URL is requested exactly once.
	launchURL := startURL
	if guard != nil || localGuard != nil || s.downloadDeny {
		launchURL = "about:blank"
		// A restored profile could reopen its last tabs before policy setup.
		if enc != nil {
			if err := clearSessionRestore(workDir); err != nil {
				if guard != nil {
					guard.Close()
				}
				return nil, err
			}
		}
	}
	proc, err := launchCobrowseProc(s.profile, launchURL, lo)
	if err != nil {
		if guard != nil {
			guard.Close()
		}
		return nil, err
	}
	var guardStopped <-chan struct{}
	if guard != nil {
		guardStopped = guardProc(proc, guard, s.id)
	}
	// Best-effort pidfile so a future process can reap this browser + Xvfb if THIS
	// process is SIGKILLed before graceful teardown. A write failure is non-fatal:
	// the session still runs and graceful stop still reaps it in-process.
	writeSessionPidfile(s.profile, os.Getpid(), proc.browserPID, proc.xvfbPID, currentProcessStartToken())

	// Learn the browser's CDP id before the session is visible and before the
	// chooser watcher exists, on every OS, so the watcher can always verify it.
	if proc.browserID == "" && proc.debugPort > 0 {
		if id, err := resolveBrowserID(proc.debugPort, s.profile); err == nil {
			proc.browserID = id
		}
	}
	// Prove the browser really sends traffic through its guard
	// before the session becomes usable (a managed proxy policy could route
	// it elsewhere). Stopping the proc also closes the guard. This runs
	// before the page set below exists, so the canary's short-lived tab is
	// never tracked (or picked as the active page).
	if guard != nil || localGuard != nil {
		routeGuard := guard
		if routeGuard == nil {
			routeGuard = localGuard
		}
		if err := egressRouteCheck(proc, routeGuard); err != nil {
			dropTargetSet(proc.debugPort)
			_ = proc.stop()
			return nil, err
		}
	}
	if s.effectWanted {
		watcher, err := startEffectWatcher(s, proc, guard, func() { _ = m.Stop(s.id) })
		if err != nil {
			_ = proc.stop()
			return nil, err
		}
		s.mu.Lock()
		s.effectWatcher = watcher
		s.mu.Unlock()
	}
	// Configure the page policy before the session is visible to status or
	// actions, so no page is ever accepted without it.
	if s.tracking {
		dropTargetSet(proc.debugPort)
		targetSetFor(proc.debugPort).configure(s.id, tpolicy, tevent)
	}
	s.mu.Lock()
	s.proc = proc
	s.quietLaunch = lo.Quiet
	s.noExternalProtocols = lo.NoExternalProtocols
	s.state = SessionRunning
	s.persistent = enc != nil
	if guard != nil {
		s.effectProxy = guard
		s.egress = EgressProxyOnly
		if nodePublicOnly {
			s.egress = EgressPublicOnly
		}
	} else if localGuard != nil {
		s.egress = EgressPublicOnly
	}
	s.mu.Unlock()
	s.startChooserWatch(proc.debugPort)
	// Durable registry record so a restart by exec can re-adopt this session.
	s.persistRecord()
	if proc.downloadFailed != nil {
		go m.watchDownloadGuard(s.id, proc.downloadFailed, proc.downloadStopped)
	}
	if guard != nil {
		go m.watchGuard(s.id, guard.Failed(), guardStopped)
	}
	m.startEgressSweep()
	return proc, nil
}

// watchDownloadGuard tears down a browser when its download policy connection
// disappears. Chrome may reset its download directory when that connection closes.
func (m *CobrowseSessionManager) watchDownloadGuard(id string, failed, stopped <-chan struct{}) {
	select {
	case <-stopped:
	case <-failed:
		log.Printf("[cobrowse] session %s: download watcher stopped unexpectedly; stopping the session", id)
		_ = m.Stop(id)
	}
}

// SessionStatus returns the queryable state of one session.
func (m *CobrowseSessionManager) SessionStatus(id string) (CobrowseSessionStatus, bool) {
	m.Recover()
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return CobrowseSessionStatus{}, false
	}
	return s.status(), true
}

// List returns the status of every tracked session.
func (m *CobrowseSessionManager) List() []CobrowseSessionStatus {
	m.Recover()
	m.mu.Lock()
	all := make([]*cobrowseSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()
	out := make([]CobrowseSessionStatus, 0, len(all))
	for _, s := range all {
		out = append(out, s.status())
	}
	return out
}

// MarkAttached flips a session to the attached state (a viewer/human is watching).
// The screencast + input bridge (issue #794) calls this; it is a no-op hook here that
// only records the state so status reflects it. Returns false for an unknown session.
func (m *CobrowseSessionManager) MarkAttached(id string) bool { return m.setAttached(id, true) }

// MarkDetached returns an attached session to the running state.
func (m *CobrowseSessionManager) MarkDetached(id string) bool { return m.setAttached(id, false) }

func (m *CobrowseSessionManager) setAttached(id string, attached bool) bool {
	m.mu.Lock()
	s, ok := m.sessions[id]
	m.mu.Unlock()
	if !ok {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Never override a terminal/launching state: attach only makes sense once running.
	if s.state == SessionRunning && attached {
		s.state = SessionAttached
	} else if s.state == SessionAttached && !attached {
		s.state = SessionRunning
	}
	return true
}

// Stop tears down one session (browser + Xvfb) and removes its throwaway profile dir.
// Safe to call for an unknown id (returns nil) so a double-stop is not an error.
func (m *CobrowseSessionManager) Stop(id string) error {
	if recoveryScopedID(id) {
		return m.stopRecoveryScoped(id)
	}
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok {
		s.mu.Lock()
		s.closeRecordingDriverLocked()
		s.mu.Unlock()
	}
	delete(m.sessions, id)
	m.mu.Unlock()
	if !ok {
		return nil
	}
	return s.teardown()
}

// StopAll tears down every session. Called on node shutdown so no browser or virtual
// display orphans across a worker restart. Best-effort: a failure on one session does
// not skip the rest; the last error is returned.
func (m *CobrowseSessionManager) StopAll() error {
	m.stopEgressSweep()
	m.mu.Lock()
	all := m.takeAllLocked()
	m.mu.Unlock()

	var lastErr error
	for _, s := range all {
		if err := m.stopRemoved(s); err != nil {
			lastErr = err
		}
	}
	return lastErr
}

// teardown kills the session's processes (if launched), persists the encrypted
// profile (only if the browser actually ran), Closes the profile, and removes the
// plaintext working dir on legacy cleanup paths, so the profile is
// always Closed exactly-effectively-once (Close is idempotent). Scoped recovery
// instead uses finishRecoveryCleanup to retain custody across retryable failure.
func (s *cobrowseSession) teardown() error {
	s.teardownMu.Lock()
	defer s.teardownMu.Unlock()
	s.mu.Lock()
	s.closeRecordingDriverLocked()
	s.endHandoffTraceLocked()
	proc := s.proc
	s.proc = nil
	effectWatcher := s.effectWatcher
	s.effectWatcher = nil
	viewportConn, viewportCancel := s.viewportConn, s.viewportCancel
	s.viewportConn, s.viewportCancel = nil, nil
	throttle := s.throttle
	s.throttle = nil
	profile := s.profile
	workDir := sealDir(profile, s.workDir)
	enc := s.encProfile
	s.encProfile = nil
	regDir := s.regDir
	generation := s.generation
	s.mu.Unlock()
	if effectWatcher != nil {
		effectWatcher.Close()
	}
	if viewportCancel != nil {
		viewportCancel()
	}
	if viewportConn != nil {
		viewportConn.Close()
	}
	if throttle != nil {
		throttle.conn.Close()
	}
	s.quiesceStaging()
	// A stopped session leaves no registry record: it did not "end" unexpectedly.
	if regDir != "" {
		deleteLiveRecordGeneration(regDir, s.id, generation)
	}

	var err error
	if enc != nil && proc != nil {
		// A persistent profile is sealed from what the browser wrote to disk.
		// Chromium keeps recent cookie and login writes in memory and commits
		// them in batches, so a hard kill right after a login would seal a
		// profile without it. Ask the browser to close first (bounded), then
		// kill whatever is left as before. Throwaway sessions skip this.
		closeBrowserGracefully(proc)
	}
	if proc != nil && proc.stop != nil {
		err = proc.stop()
	}
	if proc != nil {
		dropTargetSet(proc.debugPort)
	}
	reapErr, stageErr := s.settleBeforeSeal(proc)
	if enc != nil {
		// Persist ONLY if the browser ran (proc != nil): a failed launch never
		// produced new state, and sealing an empty/partial working dir would
		// overwrite a good profile with nothing.
		if proc != nil {
			if reapErr != nil {
				// A live helper may be writing a torn database: keep the
				// previous ciphertext rather than seal over it.
				if err == nil {
					err = reapErr
				}
			} else if stageErr != nil {
				if err == nil {
					err = stageErr
				}
			} else if s.recoveryPersisted {
				// Recovery cleanup already sealed this exact working copy.
			} else if perr := enc.Persist(workDir); perr != nil && err == nil {
				err = perr
			}
		}
		// Close zeroes the unlocked key material and releases the profile's
		// single-session lock, always — even when Persist failed above —
		// unless recovery cleanup already closed it.
		if !s.recoveryClosed {
			_ = enc.Close()
		}
	}
	// Remove the plaintext working dir so a stopped session leaves no decrypted
	// cookies (and no throwaway state) behind. The pidfile lives under it and goes
	// too. For a persistent profile the durable state now lives only as ciphertext.
	if profile != "" {
		rerr, r := removeProfileWorkDir(profile, proc)
		if r != nil && reapErr == nil {
			reapErr = r
		}
		if rerr != nil && enc != nil && err == nil {
			// A persistent session's working dir holds decrypted cookies; a
			// failure to remove it must be visible, never silent.
			err = fmt.Errorf("the decrypted working copy of a saved profile could not be removed from %s: %w", profile, rerr)
		}
	}
	if reapErr != nil && err == nil {
		err = reapErr
	}
	return err
}

// sealDir is the directory a persistent profile is sealed from: the
// session's workDir (the container profile subdirectory for a container
// session), else the session dir itself.
func sealDir(profile, workDir string) string {
	if workDir == "" {
		return profile
	}
	return workDir
}

// quiesceStaging is the first step of every stop: no chooser is filled and no
// stage may start from here on (one already running has finished), and staged
// user files are removed first, so a persistent profile's sealed copy can never
// contain them. The removal here is best effort; settleBeforeSeal checks again.
func (s *cobrowseSession) quiesceStaging() {
	s.stopChooserWatch()
	s.closeStaging()
	_ = s.removeStagingDir()
}

// settleBeforeSeal runs after the browser process stopped and before anything
// is sealed. The main process is dead; its helpers may not be yet, and they
// recreate files under the profile, so nothing is sealed until they are gone
// (citadel-cli#1836). The staging dir is removed again (the browser may have
// held a staged file open). A non-nil result from either means the profile
// must not be sealed.
func (s *cobrowseSession) settleBeforeSeal(proc *cobrowseProc) (reapErr, stageErr error) {
	if proc != nil {
		reapErr = reapProfileUsers(s.profile, proc.browserScope)
	}
	return reapErr, s.removeStagingDir()
}

// removeProfileWorkDir removes the plaintext session dir. A helper can recreate
// the tree after a removal that succeeded, so with a browser involved it
// re-reaps and re-checks until the dir is gone. reapErr is the first reap
// failure seen here.
func removeProfileWorkDir(profile string, proc *cobrowseProc) (rerr, reapErr error) {
	rerr = removeSessionDir(profile)
	for i := 0; proc != nil && i < 3; i++ {
		if r := reapProfileUsers(profile, proc.browserScope); r != nil && reapErr == nil {
			reapErr = r
		}
		if _, serr := os.Lstat(profile); os.IsNotExist(serr) {
			rerr = nil
			break
		}
		rerr = removeSessionDir(profile)
	}
	return rerr, reapErr
}

// status computes the live queryable state, detecting a crashed browser via the
// reaper channel so a dead session reports SessionExited rather than a stale running.
//
// The CDP probe (pickTarget) runs OUTSIDE s.mu: it is an HTTP round-trip that can take
// up to a few seconds against a wedged endpoint, and teardown() also takes s.mu -- so
// probing under the lock would let a hung CDP endpoint add that latency to every
// Stop/StopAll of this session (and, since List calls status() per session serially,
// to every session status in the list). st is a local, unshared struct, so filling in
// its URL after unlocking is race-free.
func (s *cobrowseSession) status() CobrowseSessionStatus {
	return s.statusCtx(context.Background())
}

// statusCtx is status under the caller's context, so an action's one budget
// covers its read-back.
func (s *cobrowseSession) statusCtx(parent context.Context) CobrowseSessionStatus {
	st := s.statusProbed(parent)
	s.applyFirstLoad(&st)
	return withBrowserInterstitial(st)
}

func (s *cobrowseSession) statusProbed(parent context.Context) (st CobrowseSessionStatus) {
	var probePort int
	st, probePort = s.statusBase()
	if probePort == 0 {
		return st
	}
	defer s.withViewportMetrics(parent, probePort, &st)
	s.mu.Lock()
	tracking := s.tracking
	s.mu.Unlock()
	if tracking {
		ctx, cancel := context.WithTimeout(parent, targetSyncTimeout)
		snap, err := targetSetFor(probePort).sync(ctx, probePort)
		cancel()
		if err == nil {
			st.Targets = snap.Targets
			st.OpenTargets = len(snap.Targets)
			st.ActiveTarget = snap.Active
			s.mu.Lock()
			st.Device = s.deviceLocked(snap.Active)
			if s.throttle != nil && !strings.HasSuffix(s.throttle.page, "/"+snap.Active) {
				// The throttle is on a page that is no longer the active one.
				st.Throttle = ThrottleNone
			}
			s.mu.Unlock()
			for _, tg := range snap.Targets {
				if tg.Active {
					st.URL = tg.URL
				}
			}
			s.noteURL(st.URL)
		} else {
			st.URL = s.cachedURL()
		}
		return st
	}
	ctx, cancel := context.WithTimeout(parent, cobrowseStatusProbeTimeout)
	t, err := pickTargetContext(ctx, probePort)
	cancel()
	if err != nil {
		// A slow or wedged endpoint reports the last URL seen rather than
		// stalling the status call.
		st.URL = s.cachedURL()
		return st
	}
	st.URL = t.URL
	s.noteURL(t.URL)
	s.mu.Lock()
	st.Device = s.deviceLocked(t.ID)
	s.mu.Unlock()
	return st
}

func (s *cobrowseSession) noteURL(u string) {
	if u == "" {
		return
	}
	s.mu.Lock()
	s.lastURL = u
	s.mu.Unlock()
}

func (s *cobrowseSession) cachedURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastURL
}

// statusNoProbe is status() without any CDP probe; the caller fills URL.
func (s *cobrowseSession) statusNoProbe() CobrowseSessionStatus {
	st, _ := s.statusBase()
	return st
}

func (s *cobrowseSession) statusBase() (CobrowseSessionStatus, int) {
	s.mu.Lock()
	st := CobrowseSessionStatus{
		ID:              s.id,
		State:           s.state,
		Profile:         s.profile,
		Driver:          driverFor(s.humanDrivingLocked()),
		Generation:      s.generation,
		Egress:          s.egress,
		ViewportControl: CobrowseViewportV1,
		Device:          s.deviceLocked(""),
		DevicePresets:   DevicePresetsV1,
		Throttle:        s.throttleLocked(),
		NetworkThrottle: NetworkThrottleV1,
	}
	if s.effectWatcher != nil {
		st.EffectGuard = "held_effects_v1"
		st.EffectApprovalID = s.effectApprovalID
		st.EffectGuardArmed = s.effectWatcher.armed.Load() && !s.effectWatcher.closed.Load() && !s.effectGap
		st.EffectGuardGap = s.effectGap
		st.HeldEffects = s.effectWatcher.table.List(time.Now())
	} else if s.effectStandby {
		st.EffectGuard = "standby_v1"
	}
	if s.networkCaptureLocked() != nil {
		st.NetworkCapture = NetworkCaptureV1
	}
	st.Features = []string{CobrowseActionReplayV1}
	if !s.tracking {
		st.FileUploadPageFence = FileUploadPageFenceV1
		st.InputEdit = InputEditV1
	} else {
		st.Features = append(st.Features, "tabs", DevicePresetsV1, ConsoleCaptureV1)
	}
	// Batch fill, snapshot, find and the site fence run on tracked and
	// untracked sessions alike.
	st.BatchFill = BatchFillV1
	st.ConsoleCapture = ConsoleCaptureV1
	st.Snapshot = SnapshotV1
	st.FindText = FindTextV1
	st.WriteSiteFence = WriteSiteFenceV1
	if s.chooser != nil {
		c := *s.chooser
		st.FileChooser = &c
	}
	if !s.startedAt.IsZero() {
		st.StartedAt = s.startedAt.UTC().Format(time.RFC3339)
	}
	var probePort int
	if s.proc != nil {
		st.DebugPort = s.proc.debugPort
		st.Display = s.proc.display
		st.Browser = s.proc.browser
		st.BrowserVersion = s.proc.browserVersion
		select {
		case <-s.proc.exited:
			// The browser died while we still track it: terminal state.
			st.State = SessionExited
		default:
		}
		if st.State == SessionRunning || st.State == SessionAttached {
			probePort = s.proc.debugPort
		}
	}
	s.mu.Unlock()
	return st, probePort
}

// defaultLaunchCobrowseProc launches through this OS's browser runner (see
// cobrowse_runner.go): the managed-Xvfb runner on Linux, the headless Job
// Object runner on Windows.
func defaultLaunchCobrowseProc(profileDir, startURL string, lo LaunchOptions) (*cobrowseProc, error) {
	// Every runner (Xvfb, Windows headless) is reached only through here, so
	// the start-URL gate holds even for a caller that skips the manager's.
	if err := ValidateCobrowseURL(startURL); err != nil {
		return nil, err
	}
	proc, err := activeBrowserRunner.Launch(profileDir, startURL, lo)
	if err != nil {
		return nil, err
	}
	if lo.Pipe && !cdppipe.IsHandle(proc.debugPort) {
		// Fail closed: never run a pipe session behind a TCP automation port.
		if proc.stop != nil {
			_ = proc.stop()
		}
		return nil, errPipeRefused
	}
	if lo.NoExternalProtocols && !proc.externalProtocolsBlocked {
		// Fail closed: a runner that ignored the option leaves handlers live.
		if proc.stop != nil {
			_ = proc.stop()
		}
		return nil, errExternalProtocolsNotBlocked
	}
	if err := configureSessionDownloadsPolicy(proc, profileDir, lo.DownloadDeny); err != nil {
		if proc != nil && proc.stop != nil {
			_ = proc.stop()
		}
		return nil, err
	}
	fillBrowserVersion(proc)
	return proc, nil
}

// fillBrowserVersion records the launched browser's product version for status.
// Best effort: a version that cannot be read is omitted, it never fails the
// session.
func fillBrowserVersion(proc *cobrowseProc) {
	if proc == nil || proc.browserVersion != "" {
		return
	}
	if v, err := browserProductVersion(proc.debugPort); err == nil {
		proc.browserVersion = v
	}
}

// configureSessionDownloads keeps Chrome's downloads inside the private working
// profile. The container sees that same directory at /profile. A persistent
// profile seals it on stop; a throwaway session removes it with the profile.
func configureSessionDownloads(proc *cobrowseProc, profileDir string) error {
	return configureSessionDownloadsPolicy(proc, profileDir, false)
}

func configureSessionDownloadsPolicy(proc *cobrowseProc, profileDir string, deny bool) error {
	if proc == nil || proc.debugPort <= 0 {
		return errors.New("configure session downloads: browser has no CDP port")
	}
	path := filepath.Join(profileDir, "downloads")
	browserPath := path
	if proc.containerID != "" {
		path = filepath.Join(profileDir, containerProfileSubdir, "downloads")
		browserPath = "/profile/downloads"
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return fmt.Errorf("create session downloads: %w", err)
	}
	if !privateSessionDownloadsDir(path) {
		return fmt.Errorf("session downloads must be a private directory: %s", path)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, err := fetchCDPBrowserWSContext(ctx, proc.debugPort)
	if err != nil {
		return fmt.Errorf("discover session browser for downloads: %w", err)
	}
	id := proc.browserID
	if id == "" {
		id, err = resolveBrowserID(proc.debugPort, profileDir)
		if err != nil {
			return fmt.Errorf("verify session browser for downloads: %w", err)
		}
	}
	want := fmt.Sprintf("ws://127.0.0.1:%d/devtools/browser/%s", proc.debugPort, id)
	if ws != want {
		return fmt.Errorf("configure session downloads: %w", errCDPImpostor)
	}
	conn, _, err := cdppipe.Dialer().DialContext(ctx, ws, nil)
	if err != nil {
		return fmt.Errorf("connect session download events: %w", err)
	}
	conn.SetReadLimit(1024 * 1024)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	params := map[string]any{"behavior": "allowAndName", "downloadPath": browserPath, "eventsEnabled": true}
	if deny {
		params = map[string]any{"behavior": "deny", "eventsEnabled": true}
	}
	if err := conn.WriteJSON(map[string]any{"id": 1, "method": "Browser.setDownloadBehavior", "params": params}); err != nil {
		conn.Close()
		return fmt.Errorf("configure session downloads: %w", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		var reply struct {
			ID    int             `json:"id"`
			Error json.RawMessage `json:"error"`
		}
		if err := conn.ReadJSON(&reply); err != nil {
			conn.Close()
			return fmt.Errorf("confirm session downloads: %w", err)
		}
		if reply.ID == 1 {
			if len(reply.Error) != 0 {
				conn.Close()
				return fmt.Errorf("configure session downloads: CDP error %s", reply.Error)
			}
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	done := make(chan struct{})
	failed := make(chan struct{})
	stopped := make(chan struct{})
	proc.downloads = &sessionDownloadEvents{}
	go watchSessionDownloads(conn, path, done, failed, stopped, proc.downloads, deny)
	innerStop := proc.stop
	var stopOnce sync.Once
	var stopErr error
	proc.stop = func() error {
		stopOnce.Do(func() {
			close(stopped)
			if innerStop != nil {
				stopErr = innerStop()
			}
			conn.Close()
			<-done
			removePartialDownloads(path)
		})
		return stopErr
	}
	proc.browserID = id
	proc.downloadFailed, proc.downloadStopped = failed, stopped
	return nil
}

func privateSessionDownloadsDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && (runtime.GOOS == "windows" || info.Mode().Perm()&0o077 == 0)
}

// watchSessionDownloads gives a completed GUID file a safe human-readable
// suffix. The GUID prefix keeps same-named downloads distinct.
func watchSessionDownloads(conn *websocket.Conn, dir string, done, failed chan<- struct{}, stopped <-chan struct{}, progress *sessionDownloadEvents, denied ...bool) {
	defer close(done)
	names := map[string]string{}
	for {
		var event struct {
			Method string `json:"method"`
			Params struct {
				GUID              string  `json:"guid"`
				SuggestedFilename string  `json:"suggestedFilename"`
				State             string  `json:"state"`
				ReceivedBytes     float64 `json:"receivedBytes"`
				TotalBytes        float64 `json:"totalBytes"`
			} `json:"params"`
		}
		if err := conn.ReadJSON(&event); err != nil {
			select {
			case <-stopped:
			default:
				close(failed)
			}
			return
		}
		guid := event.Params.GUID
		if !safeDownloadGUID(guid) {
			continue
		}
		switch event.Method {
		case "Browser.downloadWillBegin":
			if len(denied) != 0 && denied[0] {
				log.Printf("[cobrowse] audit download_refused session=%s reason=policy", filepath.Base(filepath.Dir(dir)))
				continue
			}
			if _, known := names[guid]; !known && len(names) >= maxSessionDownloads {
				close(failed)
				return
			}
			names[guid] = safeDownloadName(event.Params.SuggestedFilename)
			progress.update(guid, names[guid], "in_progress", 0, 0)
		case "Browser.downloadProgress":
			state := event.Params.State
			switch state {
			case "inProgress":
				state = "in_progress"
			case "completed", "canceled":
			default:
				close(failed)
				return
			}
			progress.update(guid, names[guid], state, int64(event.Params.ReceivedBytes), int64(event.Params.TotalBytes))
			if event.Params.State == "completed" && names[guid] != "" {
				_ = os.Rename(filepath.Join(dir, guid), filepath.Join(dir, guid+"-"+names[guid]))
			}
			if event.Params.State == "completed" || event.Params.State == "canceled" {
				delete(names, guid)
			}
		}
	}
}

var downloadGUIDPattern = regexp.MustCompile(`^[a-fA-F0-9-]{1,64}$`)

func safeDownloadGUID(guid string) bool { return downloadGUIDPattern.MatchString(guid) }

func safeDownloadName(raw string) string {
	name := filepath.Base(strings.ReplaceAll(raw, `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return -1
		}
		return r
	}, name)
	name = strings.Trim(name, " .")
	if name == "." || name == ".." {
		return ""
	}
	if len(name) > 160 {
		var bounded strings.Builder
		for _, r := range name {
			if bounded.Len()+utf8.RuneLen(r) > 160 {
				break
			}
			bounded.WriteRune(r)
		}
		name = bounded.String()
	}
	return name
}

func removePartialDownloads(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".crdownload") {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// stopBrowserProc kills the browser first, then the Xvfb (so the browser is never
// left without a display mid-shutdown), each with a bounded wait on its reaper so a
// hung child cannot wedge shutdown. Safe to call once.
func stopBrowserProc(cmd *exec.Cmd, exited <-chan struct{}, xvfb *exec.Cmd, xvfbExited <-chan struct{}) error {
	var firstErr error
	if cmd != nil && cmd.Process != nil {
		if err := cmd.Process.Kill(); err != nil && !isProcessGoneErr(err) {
			firstErr = fmt.Errorf("kill browser: %w", err)
		}
		waitBounded(exited)
	}
	if xvfb != nil && xvfb.Process != nil {
		if err := xvfb.Process.Kill(); err != nil && !isProcessGoneErr(err) && firstErr == nil {
			firstErr = fmt.Errorf("kill Xvfb: %w", err)
		}
		waitBounded(xvfbExited)
	}
	return firstErr
}

// waitBounded waits for ch or a 5s ceiling, whichever first, so teardown never blocks
// indefinitely on a child that refuses to die.
func waitBounded(ch <-chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
	}
}

// pidOf returns a started command's PID, or 0 when it has no process handle.
func pidOf(cmd *exec.Cmd) int {
	if cmd == nil || cmd.Process == nil {
		return 0
	}
	return cmd.Process.Pid
}

// writeSessionPidfile records the OWNING citadel process PID plus the browser and
// Xvfb PIDs under the session dir, so a later process's sweep can reap the browser +
// Xvfb if the owner dies before graceful teardown -- while leaving sessions of a
// still-live sibling process (e.g. the control-center worker running beside
// `citadel work`) untouched.
//
// ownerStart is an OS-specific identity token for the owner process (on Windows,
// its creation time) so a later sweep can tell the recorded owner apart from an
// unrelated process that reused its PID. Zero means "not recorded" and keeps the
// historical three-line format byte-for-byte.
func writeSessionPidfile(profileDir string, ownerPID, browserPID, xvfbPID int, ownerStart int64) {
	path := filepath.Join(profileDir, sessionPidfileName)
	content := fmt.Sprintf("%d\n%d\n%d\n", ownerPID, browserPID, xvfbPID)
	if ownerStart != 0 {
		content += fmt.Sprintf("%d\n", ownerStart)
	}
	// Never write through a symlink: replace the entry with a fresh file by
	// rename, so a planted link is dropped and its target is not touched.
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		if os.Remove(path) != nil {
			return
		}
	}
	tmp, err := os.CreateTemp(profileDir, ".pid-")
	if err != nil {
		return
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(content)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Chmod(name, 0o600) != nil || os.Rename(name, path) != nil {
		os.Remove(name)
	}
}

// readSessionPidfile parses the owner, browser, and Xvfb PIDs from a session dir's
// pidfile. Missing or malformed lines yield 0 (skip), never an error, so a partial
// file still lets the sweep reap whatever it can.
func readSessionPidfile(profileDir string) (ownerPID, browserPID, xvfbPID int) {
	data, err := os.ReadFile(filepath.Join(profileDir, sessionPidfileName))
	if err != nil {
		return 0, 0, 0
	}
	lines := strings.Fields(string(data))
	if len(lines) > 0 {
		ownerPID, _ = strconv.Atoi(lines[0])
	}
	if len(lines) > 1 {
		browserPID, _ = strconv.Atoi(lines[1])
	}
	if len(lines) > 2 {
		xvfbPID, _ = strconv.Atoi(lines[2])
	}
	return ownerPID, browserPID, xvfbPID
}

// readSessionOwnerStart returns the owner identity token from the pidfile's
// optional fourth line, or 0 when absent or malformed.
func readSessionOwnerStart(profileDir string) int64 {
	data, err := os.ReadFile(filepath.Join(profileDir, sessionPidfileName))
	if err != nil {
		return 0
	}
	lines := strings.Fields(string(data))
	if len(lines) < 4 {
		return 0
	}
	v, err := strconv.ParseInt(lines[3], 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// ensureCobrowseBaseDir makes sure the session base dir exists, is owned by the
// current user, and is not group/other-writable -- creating it (0o700) when absent so
// the normal, no-prior-state path always passes. sweep() must call this BEFORE it
// trusts any pidfile found under the dir: the parent lives under a shared, world-
// writable os.TempDir(), so without this check a local unprivileged user could
// pre-create the dir (or leave a stale one group/other-writable) and plant a pidfile
// naming an arbitrary PID for a future sweep -- often running as root under systemd,
// see CLAUDE.md's worker-watchdog notes -- to kill. Deliberately never modifies an
// EXISTING dir that fails the check (no auto-chmod/chown): the caller refuses to sweep
// instead.
func ensureCobrowseBaseDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			// Windows: replace the inherited ACL with an explicit owner-only DACL.
			// A dir that cannot be secured is removed again so the next call
			// does not trust an inherited, possibly shared ACL. No-op on Unix,
			// where MkdirAll's 0o700 already is the owner-only guarantee.
			if err := secureNewCobrowseBaseDir(dir); err != nil {
				_ = os.Remove(dir)
				return err
			}
			// MkdirAll also succeeds if another process created the dir in
			// the meantime, with whatever mode or owner it chose, so check
			// what is actually there before trusting it.
			info, err = os.Lstat(dir)
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return fmt.Errorf("cobrowse base dir %s exists and is not a directory", dir)
			}
			return validateCobrowseBaseDirPerms(dir, info)
		}
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("cobrowse base dir %s exists and is not a directory", dir)
	}
	return validateCobrowseBaseDirPerms(dir, info)
}

// sweep reaps sessions orphaned by a CRASHED/SIGKILLed process: for every session dir
// under baseDir whose owning citadel process is no longer alive, it identity-verifies
// and kills the recorded browser + Xvfb PIDs, then removes the dir. Dirs owned by a
// still-live process are left alone -- multiple citadel processes on one host (e.g.
// `citadel work` beside the control-center worker) share this parent dir, and one must
// never reap another's live sessions. Runs once, before this process's first
// StartSession. Reuses the injectable pidKiller / pidAlive seams from
// cobrowse_orphan.go plus processMatchesRole from cobrowse_identity.go.
//
// SECURITY: a pidfile is an on-disk claim from a PRIOR process, not a guarantee -- PIDs
// are recycled by the OS, this base dir survives a reboot (plain /tmp, often not
// tmpfs), and the recorded PID could by now belong to an unrelated process (sshd, a
// user shell, ...). Two independent gates protect the kill:
//  1. ensureCobrowseBaseDir, above, confirms the pidfiles themselves are trustworthy
//     (nobody else could have planted this directory).
//  2. processMatchesRole confirms, PID by PID, that the specific PID we are about to
//     SIGKILL is STILL the browser/Xvfb it was recorded as, via /proc/<pid>/cmdline.
//     A PID that fails this check is never killed -- only the stale dir is cleaned up.
func (m *CobrowseSessionManager) sweep() {
	// Re-adopt sessions that survived a restart BEFORE the sweep, which would
	// otherwise reap them as orphans (citadel-cli#1546).
	m.recoverSessions()
	activeBrowserRunner.SweepOrphans(m.baseDir)
	// Containers are swept by label, never by pidfile: only the node-wide manager
	// does it, and a session is live when the manager tracks it or a live or
	// suspended registry record names it.
	if cs, ok := activeBrowserRunner.(containerSweeper); ok && m.useResolver {
		cs.sweepContainers(m.baseDir, m.sessionIsLive)
	}
}

func (m *CobrowseSessionManager) sessionIsLive(id string) bool {
	m.mu.Lock()
	_, ok := m.sessions[id]
	m.mu.Unlock()
	if ok {
		return true
	}
	rec, err := loadRecord(m.registryDir(), id)
	return err == nil && (rec.State == RecordLive || rec.State == RecordSuspended)
}

// sweepXvfbSessions is the Linux runner's orphan sweep; see sweep above.
func sweepXvfbSessions(baseDir string) {
	if err := ensureCobrowseBaseDir(baseDir); err != nil {
		log.Printf("[cobrowse] refusing session sweep of %s: %v", baseDir, err)
		return
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return // no parent dir yet: nothing to reap
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(baseDir, e.Name())
		if _, keep := sweepProtected.Load(dir); keep {
			continue // re-adopted by this process
		}
		ownerPID, browserPID, xvfbPID := readSessionPidfile(dir)
		// Skip a dir whose owning process is still alive: it is not an orphan, and its
		// browser belongs to a live sibling worker.
		if ownerPID > 0 && ownerPID != os.Getpid() && pidAlive(ownerPID) {
			continue
		}
		sweepKillIfVerified(browserPID, roleCobrowseBrowser, "browser")
		sweepKillIfVerified(xvfbPID, roleCobrowseXvfb, "Xvfb")
		_ = os.RemoveAll(dir)
	}
}

// sweepKillIfVerified kills pid only when processMatchesRole confirms it is still the
// process sweep recorded it as for role. A mismatch or unverifiable PID is logged and
// left alone -- fail closed, never kill on doubt.
func sweepKillIfVerified(pid int, role cobrowseProcRole, label string) {
	if pid <= 0 || pid == os.Getpid() {
		return
	}
	if !processMatchesRole(pid, role) {
		log.Printf("[cobrowse] sweep: pid %d recorded as %s no longer matches (or is unverifiable); skipping kill", pid, label)
		return
	}
	_ = pidKiller(pid)
}

// EnsurePrivateDir creates dir private to the current user, or verifies an
// existing one, with the same rules as the co-browse session base dir: owner
// only and not group/other-writable on Unix; owned by the user with a
// protected owner-only DACL on Windows. An existing dir that fails is refused,
// never repaired. Local mode keeps its viewer token and audit log in such dirs.
func EnsurePrivateDir(dir string) error { return ensureCobrowseBaseDir(dir) }

// gracefulCloseWait is the whole budget for closing a persistent session's
// browser gracefully: the endpoint probe, the Browser.close call and the wait
// for the process to exit all share it, after which teardown kills as usual.
// A var for tests.
var gracefulCloseWait = 10 * time.Second

// closeBrowserGracefully sends CDP Browser.close to proc's browser target and
// waits, within gracefulCloseWait in total, for the process to exit, so
// Chromium flushes its cookie and login stores to disk. Best effort: no debug
// port, an unreadable or mismatched endpoint, or a browser that does not exit
// in time all fall through to the caller's kill.
func closeBrowserGracefully(proc *cobrowseProc) {
	if proc == nil || proc.debugPort <= 0 || proc.exited == nil {
		return
	}
	select {
	case <-proc.exited:
		return
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), gracefulCloseWait)
	defer cancel()
	ws, err := fetchCDPBrowserWSContext(ctx, proc.debugPort)
	if err != nil {
		return
	}
	// Only close the browser this session launched, on the port it owns.
	prefix := fmt.Sprintf("ws://127.0.0.1:%d/devtools/browser/", proc.debugPort)
	if !strings.HasPrefix(ws, prefix) || (proc.browserID != "" && ws != prefix+proc.browserID) {
		return
	}
	// The browser may close the socket before replying; that is success.
	_, _ = cdpDialAndSendContext(ctx, ws, "Browser.close", nil)
	select {
	case <-proc.exited:
	case <-ctx.Done():
	}
}
