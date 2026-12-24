// Package localcobrowse is Citadel local mode's co-browse owner (aceteam#13503
// design sections 2.1 to 2.5 and 4): one process per OS user that holds the
// browser sessions, the per-domain write consent, the abuse limits and the
// navigation address filter, and serves the local_cobrowse_* MCP tools.
//
// Tool classes follow the platform's split. W (write: navigate, click, type,
// select, key, scroll) needs a live, human-given grant for the registrable
// domain it acts on (aceteam#13687 D3), and a commit action (send, post, submit,
// pay, delete, or an unidentifiable target) additionally needs a human answer
// to that one action every time (D1, D2, D5). R (read:
// status, extract, screenshot) and L (lifecycle: start, handoff, resume, stop,
// wait) do not. While a human has taken control, every agent browser action,
// including screenshot and extract, is refused by the session manager.
//
// Consent can only be given by the human in the local viewer; nothing reachable
// through the MCP tool path can grant it. The viewer side lives in a later
// slice and calls ApproveDomain, Deny, Revoke, ApproveCommit, DenyCommit,
// HumanTakeControl and HumanHandBack.
package localcobrowse

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// Default local-mode limits (design section 4, "Abuse limits").
const (
	DefaultMaxSessions        = 2
	DefaultWritesPerMinute    = 120
	DefaultNavigationsPerHour = 600
	DefaultReadsPerMinute     = 120
	DefaultIdleLifetime       = 8 * time.Hour
	// DefaultGrantDuration is a domain grant's default length (aceteam#13687
	// D4); MaxGrantDuration is the longest any approval may last.
	DefaultGrantDuration = 8 * time.Hour
	MaxGrantDuration     = 24 * time.Hour
	// A domain where the user has signed in or otherwise driven the browser is
	// identity-bearing: an agent there acts as that person, so its grant gets
	// a shorter absolute cap and an idle timeout.
	IdentityGrantDuration = time.Hour
	IdentityIdleTimeout   = 15 * time.Minute
	// DefaultDenyCooldown is how long a human's deny on a domain binds every
	// session, so a new session cannot immediately re-prompt for the same site.
	DefaultDenyCooldown = 10 * time.Minute
	// MaxWait caps one local_cobrowse_wait call so it stays inside common
	// harness tool timeouts.
	MaxWait = 50 * time.Second
	// DefaultExtractChars and MaxExtractChars bound extract output.
	DefaultExtractChars = 4000
	MaxExtractChars     = 20000
)

// LifetimePolicy is reported in status so an agent knows when a session ends.
const LifetimePolicy = "until local_cobrowse_stop, the Citadel MCP server exiting, or 8 hours without activity"

// Browser is the slice of platform.CobrowseSessionManager the service drives.
type Browser interface {
	StartSession(startURL string) (platform.CobrowseSessionStatus, error)
	// StartSessionWithID starts a session under an id reserved earlier (a
	// locked persistent-profile session). profile may be nil (throwaway).
	// Ownership of profile passes to the browser, which Closes it on every path.
	StartSessionWithID(id, startURL string, profile platform.SessionProfile) (platform.CobrowseSessionStatus, error)
	SessionStatus(id string) (platform.CobrowseSessionStatus, bool)
	Stop(id string) error
	StopAll() error
	Navigate(id, url string) (platform.CobrowseSessionStatus, error)
	NavigateAsHuman(id, url string) (platform.CobrowseSessionStatus, error)
	Click(id, selector string, x, y *float64) (platform.CobrowseSessionStatus, error)
	Type(id, text string) (platform.CobrowseSessionStatus, error)
	// TypeWith inserts into a selector target, optionally replacing its content.
	TypeWith(id, text string, o platform.TypeOptions) (platform.CobrowseSessionStatus, error)
	Select(id, selector, value, label string) (platform.SelectResult, error)
	// InspectTarget describes what an action would act on, without acting.
	InspectTarget(id string, p platform.TargetProbe) (platform.TargetInfo, error)
	Key(id, key string) (platform.CobrowseSessionStatus, error)
	// KeyWith presses a key with a CDP modifier bitmask.
	KeyWith(id, key string, modifiers int) (platform.CobrowseSessionStatus, error)
	Scroll(id, selector string, x, y *float64, dx, dy float64) (platform.CobrowseSessionStatus, error)
	ExtractBounded(id, selector string, attrs []string, maxChars int) (platform.ExtractResult, error)
	Screenshot(id string) (string, error)
	PageState(id string) (platform.PageState, error)
	Handoff(id string) (platform.CobrowseSessionStatus, error)
	Resume(id string) (platform.CobrowseSessionStatus, error)
}

// Typed refusals. Each carries a plain next step for the agent.
var (
	ErrApprovalRequired = errors.New("approval_required: ask the user to approve AI actions on this site in the Citadel viewer, then call local_cobrowse_wait with until=approved")
	ErrApprovalDenied   = errors.New("approval_denied: the user denied AI actions in this session; do not retry writes unless the user asks")
	ErrApprovalExpired  = errors.New("approval_expired: the user's approval for this site expired; ask them to approve again in the Citadel viewer, then call local_cobrowse_wait with until=approved")
	ErrApprovalRevoked  = errors.New("approval_revoked: the user revoked AI actions for this session; ask them before trying again")
	ErrHumanDriving     = errors.New("human_driving: the user has control of this browser; call local_cobrowse_wait with until=resumed, or ask them to press Hand back")
	ErrRateLimited      = errors.New("rate_limited")
	ErrTooManySessions  = errors.New("too_many_sessions")
	ErrNoSession        = errors.New("no such co-browse session")
	// ErrProfilesUnavailable refuses a profile when this process has no
	// profile store (it cannot keep encrypted state for this user).
	ErrProfilesUnavailable = errors.New("saved browser profiles are not available in this Citadel process; omit profile to use a throwaway session")
	// ErrSessionLocked refuses every browser action until the user unlocks
	// the saved profile. The passphrase is entered only in the viewer.
	ErrSessionLocked = errors.New("locked: this session uses a saved browser profile that the user unlocks with their passphrase in the Citadel viewer; call local_cobrowse_wait with until=unlocked")
	// ErrProfileInUse refuses a second session on one saved profile.
	ErrProfileInUse = errors.New("profile_in_use: this saved profile is already open in another session; stop that session first")
)

// ProfileVaultState describes local mode's passphrase without unlocking it.
type ProfileVaultState struct {
	// Configured is true once the user has set a passphrase.
	Configured bool `json:"configured"`
	// Strong is false for a store whose secret is below the at-rest
	// threshold; such a store can never be unlocked for a profile (#820).
	Strong bool `json:"strong"`
}

// ProfileStore opens saved, encrypted browser profiles. Only the human-side
// methods (the viewer) call SetPassphrase and Open; nothing reachable through
// the MCP tool path ever holds a passphrase.
type ProfileStore interface {
	// ValidateName checks a profile name without touching disk.
	ValidateName(name string) error
	// State reports whether a passphrase is set.
	State() (ProfileVaultState, error)
	// SetPassphrase creates the store's vault. It must refuse a passphrase
	// below the at-rest threshold and require the data-loss acknowledgement.
	SetPassphrase(passphrase string, ackDataLoss bool) error
	// Open unlocks profile name. It must refuse a secret below the at-rest
	// threshold, and fail closed (no profile) on any error.
	Open(name, passphrase string) (platform.SessionProfile, error)
}

// refusal marks an error as a refusal for the audit outcome, keeping its text.
type refusal struct{ error }

func (r refusal) Unwrap() error { return r.error }

// Event is one tool call outcome, for the audit log.
type Event struct {
	SessionID string
	Action    string // tool action, e.g. "navigate"
	Class     string // "W", "R" or "L"
	Goal      string
	URL       string // target URL for start/navigate
	Selector  string
	TextLen   int // type: length only, never the text
	// Cleared is true for a type that replaced the field's content (including
	// an empty text that only cleared it). Modifiers is the CDP key mask.
	Cleared   bool
	Modifiers int
	Outcome   string
	Error     string
	// Agent is the connected MCP client's name at the time of the call.
	Agent string
	// PendingSeq is the audit seq of this write's pending record, set on
	// the outcome event.
	PendingSeq int64
	// Domain is the registrable domain a grant or commit prompt concerns.
	Domain string
	// Fingerprint is the first 16 hex characters of the action fingerprint of a
	// commit prompt, approval, denial or execution.
	Fingerprint string
	// Label is the target element's own label (a button caption), bounded and
	// stripped of control characters. Never typed text.
	Label string
}

// Config configures a Service. Zero values take the local-mode defaults.
type Config struct {
	Browser Browser
	// Uploads is the live, fail-closed local upload policy (S2). Nil denies.
	Uploads            func() UploadStatus
	MaxSessions        int
	WritesPerMinute    int
	NavigationsPerHour int
	ReadsPerMinute     int
	IdleLifetime       time.Duration
	// GrantDuration is the default domain grant length; MaxGrantDuration caps
	// any approval; IdentityGrantDuration and IdentityIdleTimeout cap grants on
	// identity-bearing domains (D4).
	GrantDuration         time.Duration
	MaxGrantDuration      time.Duration
	IdentityGrantDuration time.Duration
	IdentityIdleTimeout   time.Duration
	// DenyCooldown is how long a deny on one registrable domain binds every
	// session for this owner, so a new session cannot re-prompt right away.
	DenyCooldown time.Duration
	// URLPolicy decides which URLs may be opened. Nil uses NewURLPolicy with the
	// system resolver and ViewerPorts.
	URLPolicy URLPolicy
	// ViewerPorts reports ports the browser must never be pointed at.
	ViewerPorts func() []int
	// Now is the clock; nil uses time.Now.
	Now func() time.Time
	// BeforeAction is called after a write passes its gates and before it
	// reaches the browser; an error refuses the write. The owner records a
	// pending audit record here, so a write never runs unrecorded.
	BeforeAction func(Event) (pendingSeq int64, err error)
	// Precheck runs before every co-browse call; an error refuses the call.
	// The owner uses it to fail closed when the audit log cannot be written.
	Precheck func() error
	// AcquireOwner is called before the first session starts. A non-nil error
	// (another process already owns co-browse for this user) refuses every
	// local_cobrowse_* call. Nil means no single-instance check.
	AcquireOwner func() error
	// OnAttention is told when the human is needed (reason "approval" or
	// "handoff") or a session starts ("start"), so the viewer can be shown.
	OnAttention func(sessionID, reason string)
	// OnEvent receives every call outcome, including refusals.
	OnEvent func(Event)
	// ViewerNote is returned in local_cobrowse_start's "viewer" field: where
	// the user watches and approves. It never contains a secret.
	ViewerNote string
	// Profiles opens saved encrypted profiles. Nil refuses profile sessions.
	Profiles ProfileStore
	// NewSessionID reserves a session id for a locked session; nil uses
	// platform.NewCobrowseSessionID.
	NewSessionID func() string
}

// grantState is one domain's consent record within a session. Grants belong
// to a session and end with it (D3, D4): nothing here is persisted.
type grantState struct {
	approvedAt time.Time
	expires    time.Time
	lastUsed   time.Time
	denied     bool
	revoked    bool
}

type session struct {
	id         string
	goal       string
	startedAt  time.Time
	lastActive time.Time
	// grants is keyed by registrable domain (D3).
	grants map[string]*grantState
	// humanDrove is set once a human has driven this session's browser. The
	// session is then identity-bearing (D4): a sign-in may have happened on any
	// domain, including one reached through an SSO redirect while they drove, so
	// every grant in the session takes the identity caps.
	humanDrove bool
	// askedDomain is the domain the last refused write needed a grant for.
	askedDomain string
	// approvalAsked is set when a write was refused for lack of a grant, so
	// the viewer shows the approval card; any human answer clears it.
	approvalAsked bool
	// commit is the one pending send/post/submit/pay request; deniedFP are
	// actions the user declined (sticky for the session); lastCommit is the
	// last outcome (executed, changed, denied, failed, expired, revoked).
	commit     *pendingCommit
	deniedFP   map[string]bool
	lastCommit string
	// result is the last commit's outcome, shown on the card and in status.
	result *CommitResult
	// driverMu serializes a driver handover: the check that the user is not
	// driving and the resume itself, against the user taking control. Without
	// it a resume can take the browser back from the user, whose handover
	// lands between the two. Lock order: driverMu, then Service.mu.
	driverMu sync.Mutex
	// wmu serializes every write in the session, from the checks through the
	// probe, budgets, audit, dispatch and settle, and the human's approve
	// (which runs the approved action). Lock order: wmu, then Service.mu.
	wmu           sync.Mutex
	handoffAt     time.Time
	handoffReason string
	stoppedReason string
	// profile is the saved profile's name, or "" for a throwaway session.
	profile string
	// startURL is where a locked session opens once unlocked.
	startURL string
	// locked is true until the user unlocks the profile; no browser runs.
	locked bool
	// unlocking is set while an unlock is launching the browser, so two
	// unlock requests cannot launch twice.
	unlocking bool
	// throwaway is set when the user chose to run a profile session without
	// its saved profile.
	throwaway bool
}

// Service is the local co-browse owner.
type Service struct {
	cfg Config

	ownerMu sync.Mutex
	owned   bool

	mu       sync.Mutex
	sessions map[string]*session
	// Budgets are owner-wide, so stopping and restarting sessions never
	// resets them (design section 4 abuse limits).
	writes []time.Time
	navs   []time.Time
	reads  []time.Time
	// changed is closed and replaced on every consent, driver or lifecycle
	// change, waking local_cobrowse_wait callers.
	changed chan struct{}
	agent   string
	// denies records a human's deny per registrable domain for every session
	// of this owner, until the cooldown expires. A viewer re-ask clears it.
	denies map[string]time.Time
}

// New returns a Service.
func New(cfg Config) *Service {
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = DefaultMaxSessions
	}
	if cfg.WritesPerMinute <= 0 {
		cfg.WritesPerMinute = DefaultWritesPerMinute
	}
	if cfg.NavigationsPerHour <= 0 {
		cfg.NavigationsPerHour = DefaultNavigationsPerHour
	}
	if cfg.ReadsPerMinute <= 0 {
		cfg.ReadsPerMinute = DefaultReadsPerMinute
	}
	if cfg.IdleLifetime <= 0 {
		cfg.IdleLifetime = DefaultIdleLifetime
	}
	if cfg.GrantDuration <= 0 {
		cfg.GrantDuration = DefaultGrantDuration
	}
	if cfg.MaxGrantDuration <= 0 {
		cfg.MaxGrantDuration = MaxGrantDuration
	}
	if cfg.GrantDuration > cfg.MaxGrantDuration {
		cfg.GrantDuration = cfg.MaxGrantDuration
	}
	if cfg.IdentityGrantDuration <= 0 {
		cfg.IdentityGrantDuration = IdentityGrantDuration
	}
	if cfg.IdentityIdleTimeout <= 0 {
		cfg.IdentityIdleTimeout = IdentityIdleTimeout
	}
	if cfg.DenyCooldown <= 0 {
		cfg.DenyCooldown = DefaultDenyCooldown
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.URLPolicy == nil {
		cfg.URLPolicy = NewURLPolicy(DefaultResolver, cfg.ViewerPorts)
	}
	if cfg.NewSessionID == nil {
		cfg.NewSessionID = platform.NewCobrowseSessionID
	}
	return &Service{cfg: cfg, sessions: map[string]*session{}, changed: make(chan struct{}), denies: map[string]time.Time{}}
}

// SetAgent records the connected MCP client's name (from initialize) for the
// audit log and the viewer's "connected agent" line.
func (s *Service) SetAgent(name string) {
	s.mu.Lock()
	s.agent = strings.TrimSpace(name)
	s.mu.Unlock()
}

// Agent returns the connected MCP client's name, or "".
func (s *Service) Agent() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.agent
}

func (s *Service) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *Service) emit(ev Event) {
	if ev.Agent == "" {
		ev.Agent = s.Agent()
	}
	if s.cfg.OnEvent != nil {
		s.cfg.OnEvent(ev)
	}
}

func (s *Service) attention(id, reason string) {
	if s.cfg.OnAttention != nil {
		s.cfg.OnAttention(id, reason)
	}
}

// ensureOwner acquires the single-instance owner lock once.
func (s *Service) ensureOwner() error { return s.ensureOwnerFor(false) }

// ClaimOwner acquires the owner lock now instead of at the first co-browse
// call. The long-lived `citadel local serve` owner uses it at startup, so a
// second owner on the same account is refused before anything listens.
func (s *Service) ClaimOwner() error { return s.ensureOwner() }

// ensureOwnerFor skips Precheck for the human's safety controls (stop, take
// control): an audit failure must never leave the user unable to stop or take
// over a live session.
func (s *Service) ensureOwnerFor(humanSafety bool) error {
	// ownerMu, not mu: AcquireOwner may call back into the service (Agent).
	if s.cfg.Precheck != nil && !humanSafety {
		if err := s.cfg.Precheck(); err != nil {
			return err
		}
	}
	s.ownerMu.Lock()
	defer s.ownerMu.Unlock()
	if s.owned {
		return nil
	}
	if s.cfg.AcquireOwner != nil {
		if err := s.cfg.AcquireOwner(); err != nil {
			return err
		}
	}
	s.owned = true
	return nil
}

// reapIdleLocked stops sessions idle past the lifetime. Caller holds s.mu; the
// browser stop runs after unlocking via the returned ids.
func (s *Service) reapIdleLocked(now time.Time) []string {
	var ids []string
	for id, ss := range s.sessions {
		if now.Sub(ss.lastActive) >= s.cfg.IdleLifetime {
			ids = append(ids, id)
			delete(s.sessions, id)
		}
	}
	if len(ids) > 0 {
		s.notifyLocked()
	}
	return ids
}

// ReapIdle stops sessions idle past the lifetime. The owner calls it on a timer.
func (s *Service) ReapIdle() {
	s.mu.Lock()
	ids := s.reapIdleLocked(s.cfg.Now())
	s.mu.Unlock()
	for _, id := range ids {
		_ = s.cfg.Browser.Stop(id)
		s.emit(Event{SessionID: id, Action: "stop", Class: "L", Outcome: "stopped_idle"})
	}
}

// StartResult is local_cobrowse_start's result.
type StartResult struct {
	SessionID string `json:"session_id"`
	State     string `json:"state"`
	Driver    string `json:"driver"`
	URL       string `json:"url,omitempty"`
	Title     string `json:"title,omitempty"`
	Browser   string `json:"browser,omitempty"`
	Lifetime  string `json:"lifetime"`
	Writes    string `json:"writes"`
	Viewer    string `json:"viewer,omitempty"`
	// Profile names the saved profile; Next says what to do while locked.
	Profile string `json:"profile,omitempty"`
	Next    string `json:"next,omitempty"`
	// FirstLoad is "pending" while the start URL has not replaced about:blank
	// yet (a cold browser start can be slow); URL is then about:blank, not the
	// page. PendingOrigin is the start URL's origin only. Read the session
	// status later: it clears once the page has loaded. Nothing re-navigates.
	FirstLoad     string `json:"first_load,omitempty"`
	PendingOrigin string `json:"pending_origin,omitempty"`
}

// Start opens a new session at startURL (empty means about:blank). Navigating
// to the start URL needs no grant (platform decision 3); it still passes the
// address filter and counts toward the navigation budget. With profile set the
// session starts locked: no browser runs until the user unlocks the saved
// profile in the viewer.
func (s *Service) Start(ctx context.Context, startURL, goal, profile string) (StartResult, error) {
	ev := Event{Action: "start", Class: "L", Goal: goal, URL: startURL}
	res, err := s.start(ctx, startURL, goal, profile, &ev)
	ev.SessionID = res.SessionID
	s.finish(ev, err)
	return res, err
}

func (s *Service) start(ctx context.Context, startURL, goal, profile string, ev *Event) (StartResult, error) {
	if err := s.ensureOwner(); err != nil {
		return StartResult{}, err
	}
	profile = strings.TrimSpace(profile)
	if profile != "" {
		if s.cfg.Profiles == nil {
			return StartResult{}, ErrProfilesUnavailable
		}
		if err := s.cfg.Profiles.ValidateName(profile); err != nil {
			return StartResult{}, refusal{fmt.Errorf("invalid profile name %q: use 1 to 64 lowercase letters, digits or dashes", profile)}
		}
	}
	if strings.TrimSpace(startURL) == "" {
		startURL = "about:blank"
	}
	if err := s.cfg.URLPolicy(ctx, startURL); err != nil {
		return StartResult{}, err
	}
	s.mu.Lock()
	reaped := s.reapIdleLocked(s.cfg.Now())
	if len(s.sessions) >= s.cfg.MaxSessions {
		n := len(s.sessions)
		s.mu.Unlock()
		s.stopReaped(reaped)
		return StartResult{}, fmt.Errorf("%w: local mode allows %d co-browse sessions at once and %d are open; stop one with local_cobrowse_stop", ErrTooManySessions, s.cfg.MaxSessions, n)
	}
	if profile != "" {
		for _, other := range s.sessions {
			if other.profile == profile && !other.throwaway {
				s.mu.Unlock()
				s.stopReaped(reaped)
				return StartResult{}, ErrProfileInUse
			}
		}
		now := s.cfg.Now()
		id := s.cfg.NewSessionID()
		s.sessions[id] = &session{id: id, goal: goal, startedAt: now, lastActive: now,
			grants: map[string]*grantState{}, deniedFP: map[string]bool{},
			profile: profile, startURL: startURL, locked: true}
		s.notifyLocked()
		s.mu.Unlock()
		s.stopReaped(reaped)
		s.attention(id, "unlock")
		return StartResult{
			SessionID: id,
			State:     StateLocked,
			Profile:   profile,
			Lifetime:  LifetimePolicy,
			Writes:    "navigate, click, type, select, key and scroll need the user's approval in the Citadel viewer",
			Viewer:    s.cfg.ViewerNote,
			Next:      "The user unlocks this saved profile with their passphrase in the Citadel viewer (you never see it). Call local_cobrowse_wait with until=unlocked.",
		}, nil
	}
	s.mu.Unlock()
	s.stopReaped(reaped)

	// The start URL is a page load, so it obeys the same hourly budget as a
	// navigate: a start/stop loop must not load pages without limit. The slot
	// is reserved before the browser launches so two starts cannot both pass
	// the check at the cap (#1583, #2370).
	releaseNav := func() {}
	if startURL != "about:blank" {
		var err error
		releaseNav, err = s.reservePageLoad()
		if err != nil {
			return StartResult{}, err
		}
	}
	// Start navigates like every other write: the pending record goes down
	// before the browser runs, so the outcome links back to it (#1585).
	if startURL != "about:blank" {
		if err := s.beforeAction(ev); err != nil {
			releaseNav()
			return StartResult{}, err
		}
	}
	st, err := s.cfg.Browser.StartSession(startURL)
	if err != nil {
		releaseNav()
		return StartResult{}, err
	}
	now := s.cfg.Now()
	s.mu.Lock()
	ss := &session{id: st.ID, goal: goal, startedAt: now, lastActive: now,
		grants: map[string]*grantState{}, deniedFP: map[string]bool{}}
	s.sessions[st.ID] = ss
	s.notifyLocked()
	s.mu.Unlock()
	st, title, err := s.afterLaunch(ctx, st, startURL)
	if err != nil {
		return StartResult{}, err
	}
	s.attention(st.ID, "start")
	return StartResult{
		SessionID: st.ID,
		State:     string(st.State),
		Driver:    string(st.Driver),
		URL:       st.URL,
		Title:     title,
		Browser:   st.Browser,
		Lifetime:  LifetimePolicy,

		FirstLoad:     st.FirstLoad,
		PendingOrigin: st.PendingOrigin,
		Writes:        "navigate, click, type, select, key and scroll need the user's approval for each website in the Citadel viewer; anything that sends, posts, submits, pays or deletes asks every time",
		Viewer:        s.cfg.ViewerNote,
	}, nil
}

// StateLocked is a profile session's state until the user unlocks it.
const StateLocked = "locked"

// afterLaunch checks where a freshly launched browser landed: a start URL can
// redirect, so the landing page passes the address filter before any read can
// see it, and a refused landing closes the session.
func (s *Service) afterLaunch(ctx context.Context, st platform.CobrowseSessionStatus, startURL string) (platform.CobrowseSessionStatus, string, error) {
	title := platform.SanitizeCobrowseTitle(st.Title)
	if startURL == "about:blank" {
		return st, title, nil
	}
	res := s.settle(ctx, st.ID, "")
	if res.Title != "" {
		title = res.Title
	}
	landed := res.URL
	if landed == "" {
		landed = s.currentURL(st.ID)
	}
	if landed != "" && !strings.EqualFold(landed, "about:blank") {
		if err := s.cfg.URLPolicy(ctx, landed); err != nil {
			_ = s.stop(st.ID, "start url refused")
			return st, "", landingError(landed, "the start page redirected to a refused address, so the session was closed", "the session was closed", err)
		}
	}
	if cur, ok := s.cfg.Browser.SessionStatus(st.ID); ok {
		st.URL = cur.URL
		st.FirstLoad, st.PendingOrigin = cur.FirstLoad, cur.PendingOrigin
	}
	return st, title, nil
}

func (s *Service) stopReaped(ids []string) {
	for _, id := range ids {
		_ = s.cfg.Browser.Stop(id)
		s.emit(Event{SessionID: id, Action: "stop", Class: "L", Outcome: "stopped_idle"})
	}
}

func (s *Service) finish(ev Event, err error) {
	if err != nil {
		ev.Outcome = "refused"
		if !isRefusal(err) {
			ev.Outcome = "error"
		}
		ev.Error = err.Error()
	} else if ev.Outcome == "" {
		ev.Outcome = "ok"
	}
	s.emit(ev)
}

func isRefusal(err error) bool {
	for _, e := range []error{ErrApprovalRequired, ErrApprovalDenied, ErrApprovalExpired, ErrApprovalRevoked,
		ErrCommitApprovalRequired, ErrCommitPending, ErrCommitDenied, ErrNoPendingCommit, ErrUnknownPage, ErrTargetTooLarge, ErrTargetUnverifiable, ErrPageChanged, ErrTypeNewline, ErrTypeTargetRefused,
		ErrHumanDriving, ErrOnlyUserHandsBack, ErrRateLimited, ErrTooManySessions, ErrNavigationRefused,
		ErrProfilesUnavailable, ErrSessionLocked, ErrProfileInUse,
		platform.ErrHandedOff, platform.ErrPasswordValue, platform.ErrTypeEmptyText, platform.ErrSelectorTooLong, platform.ErrModifiersOutRange, platform.ErrKeyChordNotAllowed} {
		if errors.Is(err, e) {
			return true
		}
	}
	var r refusal
	if errors.As(err, &r) {
		return true
	}
	var oe *OwnerError
	return errors.As(err, &oe)
}

// lookup returns a tracked session, reaping idle ones first and touching it.
func (s *Service) lookup(id string) (*session, error) { return s.lookupFor(id, false) }

func (s *Service) lookupFor(id string, humanSafety bool) (*session, error) {
	if err := s.ensureOwnerFor(humanSafety); err != nil {
		return nil, err
	}
	s.mu.Lock()
	reaped := s.reapIdleLocked(s.cfg.Now())
	ss, ok := s.sessions[id]
	if ok {
		ss.lastActive = s.cfg.Now()
	}
	s.mu.Unlock()
	s.stopReaped(reaped)
	if !ok {
		return nil, fmt.Errorf("%w %q (it was stopped, timed out, or belongs to a Citadel process that has exited; start a new one)", ErrNoSession, id)
	}
	return ss, nil
}

// isLocked reports whether ss is a profile session the user has not unlocked.
func (s *Service) isLocked(ss *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return ss.locked
}

// humanDriving reports whether the user has taken control of the browser.
func (s *Service) humanDriving(id string) bool {
	st, ok := s.cfg.Browser.SessionStatus(id)
	return ok && st.Driver == platform.DriverHuman
}

// grantEvalLocked returns a domain grant's state and effective expiry. A deny
// the human made on this domain binds every session of the owner for the
// cooldown as long as that session holds no live approval: it blocks not
// only new sessions but also ones whose approval expired or was revoked, so
// they cannot re-raise a card at once (citadel-cli#2070); a session that is
// approved right now keeps its grant until it ends. On an identity-bearing
// domain the absolute cap and the idle timeout apply (D4); the check is made
// at use time, so a domain that becomes identity-bearing after an approval
// shortens that approval too. Caller holds s.mu.
func (s *Service) grantEvalLocked(ss *session, domain string, now time.Time) (string, time.Time) {
	state, exp := evalSessionGrantLocked(s, ss, domain, now)
	switch state {
	case "not_requested", "expired", "revoked":
		if until, ok := s.ownerDenyLocked(domain, now); ok {
			return "denied", until
		}
	}
	return state, exp
}

// ownerDenyLocked returns when the owner-wide deny on domain ends, pruning an
// expired one. Caller holds s.mu.
func (s *Service) ownerDenyLocked(domain string, now time.Time) (time.Time, bool) {
	until, ok := s.denies[domain]
	if !ok {
		return time.Time{}, false
	}
	if !now.Before(until) {
		delete(s.denies, domain)
		return time.Time{}, false
	}
	return until, true
}

func evalSessionGrantLocked(s *Service, ss *session, domain string, now time.Time) (string, time.Time) {
	g := ss.grants[domain]
	switch {
	case g == nil || (g.expires.IsZero() && !g.denied && !g.revoked):
		return "not_requested", time.Time{}
	case g.denied:
		return "denied", time.Time{}
	case g.revoked:
		return "revoked", time.Time{}
	}
	exp := g.expires
	if ss.humanDrove {
		if abs := g.approvedAt.Add(s.cfg.IdentityGrantDuration); abs.Before(exp) {
			exp = abs
		}
		if idle := g.lastUsed.Add(s.cfg.IdentityIdleTimeout); idle.Before(exp) {
			exp = idle
		}
	}
	if !now.Before(exp) {
		return "expired", exp
	}
	return "approved", exp
}

// requireGrant checks the domain grant for one write and, if it holds, records
// the use. A refusal remembers the domain so the viewer asks about it.
func (s *Service) requireGrant(id string, ss *session, domain string) error {
	if domain == UnknownDomain {
		return ErrUnknownPage
	}
	now := s.cfg.Now()
	s.mu.Lock()
	state, _ := s.grantEvalLocked(ss, domain, now)
	var err error
	switch state {
	case "approved":
		ss.grants[domain].lastUsed = now
	case "denied":
		err = fmt.Errorf("%w (domain %s)", ErrApprovalDenied, domain)
	case "revoked":
		err = fmt.Errorf("%w (domain %s)", ErrApprovalRevoked, domain)
	case "expired":
		err = fmt.Errorf("%w (domain %s)", ErrApprovalExpired, domain)
	default:
		err = fmt.Errorf("%w (domain %s)", ErrApprovalRequired, domain)
	}
	ask := errors.Is(err, ErrApprovalRequired) || errors.Is(err, ErrApprovalExpired)
	if ask {
		ss.askedDomain = domain
		if !ss.approvalAsked {
			ss.approvalAsked = true
			s.notifyLocked()
		}
	}
	s.mu.Unlock()
	if ask {
		s.attention(id, "approval")
	}
	return err
}

// beginWrite takes the session's write lock and runs the checks every write
// shares: the session exists, the user is not driving, and no send, post,
// submit or payment decision is outstanding (so the agent cannot change what
// the user is looking at). The caller must call unlock.
func (s *Service) beginWrite(id string) (ss *session, unlock func(), err error) {
	ss, err = s.lookup(id)
	if err != nil {
		return nil, nil, err
	}
	if s.isLocked(ss) {
		return nil, nil, ErrSessionLocked
	}
	ss.wmu.Lock()
	if s.humanDriving(id) {
		ss.wmu.Unlock()
		return nil, nil, ErrHumanDriving
	}
	s.mu.Lock()
	s.expireCommitLocked(ss, s.cfg.Now())
	pending := ss.commit != nil
	s.mu.Unlock()
	if pending {
		ss.wmu.Unlock()
		return nil, nil, ErrCommitPending
	}
	return ss, ss.wmu.Unlock, nil
}

// expireCommitLocked drops a request nobody answered. Caller holds s.mu.
func (s *Service) expireCommitLocked(ss *session, now time.Time) {
	if ss.commit != nil && now.Sub(ss.commit.requestedAt) >= PendingCommitTTL {
		s.resolveCommitLocked(ss, ss.commit, "expired", "no answer in time, not executed", now)
	}
}

// resolveCommitLocked ends the pending request with an outcome the card and
// the agent's status show. Caller holds s.mu.
func (s *Service) resolveCommitLocked(ss *session, pc *pendingCommit, state, detail string, now time.Time) {
	ss.commit = nil
	ss.lastCommit = state
	ss.result = &CommitResult{ID: pc.id, Domain: pc.domain, Action: pc.action, State: state, Detail: detail, At: now.UTC().Format(time.RFC3339)}
	s.notifyLocked()
}

// spendBudget applies the owner-wide write (and navigation) budgets. The
// returned func gives the spend back, for a write that then fails before it is
// sent (an audit failure must not use up the user's or the agent's budget).
func (s *Service) spendBudget(navigation bool) (refund func(), err error) {
	now := s.cfg.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes = pruneBefore(s.writes, now.Add(-time.Minute))
	if len(s.writes) >= s.cfg.WritesPerMinute {
		return nil, fmt.Errorf("%w: at most %d actions per minute; slow down", ErrRateLimited, s.cfg.WritesPerMinute)
	}
	if navigation {
		s.navs = pruneBefore(s.navs, now.Add(-time.Hour))
		if len(s.navs) >= s.cfg.NavigationsPerHour {
			return nil, fmt.Errorf("%w: at most %d page loads per hour", ErrRateLimited, s.cfg.NavigationsPerHour)
		}
	}
	s.writes = append(s.writes, now)
	if navigation {
		s.navs = append(s.navs, now)
	}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i := len(s.writes) - 1; i >= 0; i-- {
			if s.writes[i].Equal(now) {
				s.writes = append(s.writes[:i], s.writes[i+1:]...)
				break
			}
		}
		if navigation {
			for i := len(s.navs) - 1; i >= 0; i-- {
				if s.navs[i].Equal(now) {
					s.navs = append(s.navs[:i], s.navs[i+1:]...)
					break
				}
			}
		}
	}, nil
}

// reservePageLoad takes one page-load slot from the owner-wide hourly budget
// under the lock, before an action is dispatched. It returns a release that
// gives the slot back when the action did not load a page. A click classified
// as a fill can still navigate through page script, and sessions share the
// budget, so the check and the count are one step made before dispatch rather
// than after the load (#2370).
func (s *Service) reservePageLoad() (release func(), err error) {
	now := s.cfg.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.navs = pruneBefore(s.navs, now.Add(-time.Hour))
	if len(s.navs) >= s.cfg.NavigationsPerHour {
		return nil, fmt.Errorf("%w: at most %d page loads per hour", ErrRateLimited, s.cfg.NavigationsPerHour)
	}
	s.navs = append(s.navs, now)
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for i := len(s.navs) - 1; i >= 0; i-- {
			if s.navs[i].Equal(now) {
				s.navs = append(s.navs[:i], s.navs[i+1:]...)
				return
			}
		}
	}, nil
}

func pruneBefore(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && ts[i].Before(cutoff) {
		i++
	}
	return ts[i:]
}

// gateRead checks the session exists, the user is not driving, the owner-wide
// read budget, and that the page the agent is about to read is still on an
// allowed address (a script or delayed redirect may have moved it after the
// last check).
func (s *Service) gateRead(ctx context.Context, id string) error {
	ss, err := s.lookup(id)
	if err != nil {
		return err
	}
	if s.isLocked(ss) {
		return ErrSessionLocked
	}
	if s.humanDriving(id) {
		return ErrHumanDriving
	}
	now := s.cfg.Now()
	s.mu.Lock()
	s.reads = pruneBefore(s.reads, now.Add(-time.Minute))
	if len(s.reads) >= s.cfg.ReadsPerMinute {
		s.mu.Unlock()
		return fmt.Errorf("%w: at most %d reads per minute; slow down", ErrRateLimited, s.cfg.ReadsPerMinute)
	}
	s.reads = append(s.reads, now)
	s.mu.Unlock()
	// Fail closed: a read whose page address cannot be confirmed is refused,
	// since that page may be one the filter would reject.
	ps, err := s.cfg.Browser.PageState(id)
	if err != nil {
		return fmt.Errorf("the page address could not be checked, so the read was refused: %w", err)
	}
	if u := ps.URL; u != "" && !strings.EqualFold(u, "about:blank") {
		if err := s.cfg.URLPolicy(ctx, u); err != nil {
			_, _ = s.cfg.Browser.Navigate(id, "about:blank")
			return landingError(u, "the page moved to a refused address and was closed", "the browser was returned to a blank page", err)
		}
	}
	return nil
}

// ErrPageLoadFailed marks a page that did not load: the browser shows its own
// error page (chrome-error://), for example when the site is unreachable or
// the egress guard refused its address.
var ErrPageLoadFailed = errors.New("the page did not load: the site is unreachable or its address was refused")

// landingError explains why a landing URL was refused. A browser error page is
// a failed load, not a redirect, so it gets its own message, followed by
// outcome (what was done about it).
func landingError(landed, refused, outcome string, err error) error {
	if strings.HasPrefix(strings.ToLower(landed), "chrome-error:") {
		return fmt.Errorf("%w; %s: %w", ErrPageLoadFailed, outcome, err)
	}
	return fmt.Errorf("%s: %w", refused, err)
}

// ActionResult is the result of a write action (#13495 shape): dispatched is
// true once the input reached the browser; settled and navigated describe what
// was observed afterwards. A slow page after dispatch is never a failure.
type ActionResult struct {
	Dispatched bool   `json:"dispatched"`
	Settled    bool   `json:"settled"`
	Navigated  bool   `json:"navigated"`
	URL        string `json:"url,omitempty"`
	Title      string `json:"title,omitempty"`
	Value      string `json:"value,omitempty"`
	Label      string `json:"label,omitempty"`
	// OpenTargets is set when the session has more than one page open (a
	// popup or new tab); status lists them. URL and Title are the active page.
	OpenTargets int `json:"open_targets,omitempty"`
	// Done is false, with Effects, when the action hit its internal deadline
	// or failed after it may have acted (citadel-cli#1663). Never set on a
	// clean result, so existing consumers see no change.
	Done    *bool                   `json:"done,omitempty"`
	Effects *platform.ActionEffects `json:"effects,omitempty"`
	// Error says why a partial action stopped (deadline, refusal, failure).
	Error string `json:"error,omitempty"`
}

// partialActionResult describes a write that did not finish but may have acted.
// The error is still returned to the caller for the audit record.
func partialActionResult(err error) (ActionResult, bool) {
	ae, ok := platform.AsActionIncomplete(err)
	if !ok || !ae.Reportable() || isRefusal(err) ||
		errors.Is(err, platform.ErrNotStarted) || errors.Is(err, platform.ErrTargetChanged) || errors.Is(err, platform.ErrPageRefused) {
		return ActionResult{}, false
	}
	done := false
	eff := ae.Effects
	return ActionResult{Dispatched: eff.Dispatched, URL: ae.Status.URL, Done: &done, Effects: &eff, Error: ae.Error()}, true
}

// settleWindow is how long a write waits to observe navigation and load;
// settleMinimum is how long it waits before trusting "complete" on the old
// document, so a click-triggered navigation has time to begin.
var (
	settleWindow  = 3 * time.Second
	settleMinimum = 400 * time.Millisecond
	settlePoll    = 150 * time.Millisecond
)

func (s *Service) settle(ctx context.Context, id, before string, beforeDoc ...string) ActionResult {
	res := s.settlePage(ctx, id, before, beforeDoc...)
	if st, ok := s.cfg.Browser.SessionStatus(id); ok && len(st.Targets) > 1 {
		res.OpenTargets = len(st.Targets)
	}
	return res
}

func (s *Service) settlePage(ctx context.Context, id, before string, beforeDoc ...string) ActionResult {
	res := ActionResult{Dispatched: true}
	doc := ""
	if len(beforeDoc) > 0 {
		doc = beforeDoc[0]
	}
	start := time.Now()
	for {
		if ps, err := s.cfg.Browser.PageState(id); err == nil {
			res.URL = ps.URL
			res.Title = platform.SanitizeCobrowseTitle(ps.Title)
			if before != "" && ps.URL != before {
				res.Navigated = true
			}
			if doc != "" && ps.DocID != "" && ps.DocID != doc {
				// A new document at the same address (a reload or redirect).
				res.Navigated = true
			}
			if ps.ReadyState == "complete" && (res.Navigated || time.Since(start) >= settleMinimum) {
				res.Settled = true
				return res
			}
		}
		if time.Since(start) >= settleWindow {
			return res
		}
		select {
		case <-ctx.Done():
			return res
		case <-time.After(settlePoll):
		}
	}
}

func (s *Service) currentURL(id string) string {
	ps, err := s.cfg.Browser.PageState(id)
	if err != nil {
		return ""
	}
	return ps.URL
}

// enforceLanding refuses after the fact when a navigation (for example an
// HTTP redirect, which the pre-check cannot see) landed on a refused address,
// or on a domain with no live grant. Either way the browser is returned to a
// blank page; a missing grant also raises the approval card for that domain, so
// a redirect cannot carry the agent onto a site the user never approved.
func (s *Service) enforceLanding(ctx context.Context, id string, ss *session, res ActionResult) error {
	if res.URL == "" || !res.Navigated {
		return nil
	}
	if err := s.cfg.URLPolicy(ctx, res.URL); err != nil {
		_, _ = s.cfg.Browser.Navigate(id, "about:blank")
		return landingError(res.URL, "the page redirected to a refused address and was closed", "the browser was returned to a blank page", err)
	}
	if ss != nil {
		if err := s.requireGrant(id, ss, RegistrableDomain(res.URL)); err != nil {
			_, _ = s.cfg.Browser.Navigate(id, "about:blank")
			return fmt.Errorf("the browser landed on a site that is not approved and was returned to a blank page: %w", err)
		}
	}
	return nil
}

// finishAfter settles a dispatched write that did not reserve a page-load slot
// before dispatch (a human-approved action) and counts a page load toward the
// budget and checks where the browser landed.
func (s *Service) finishAfter(ctx context.Context, id string, ss *session, before string, navigation bool, beforeDoc ...string) (ActionResult, error) {
	res := s.settle(ctx, id, before, beforeDoc...)
	if res.Navigated || navigation {
		s.mu.Lock()
		s.navs = append(pruneBefore(s.navs, s.cfg.Now().Add(-time.Hour)), s.cfg.Now())
		s.mu.Unlock()
	}
	return res, s.enforceLanding(ctx, id, ss, res)
}

// finishReserved settles a dispatched write that reserved a page-load slot
// before dispatch and checks where the browser landed. The caller keeps the
// reservation when a page loaded (or the action was classified as a
// navigation) and gives it back when it did not, so a fill that stayed on the
// page costs no page load (#2370).
func (s *Service) finishReserved(ctx context.Context, id string, ss *session, before string, beforeDoc ...string) (ActionResult, error) {
	res := s.settle(ctx, id, before, beforeDoc...)
	return res, s.enforceLanding(ctx, id, ss, res)
}

// Navigate opens url in the session (W). An address that itself changes or ends
// something (a logout or delete path, an action=delete query) is a commit.
func (s *Service) Navigate(ctx context.Context, id, rawURL, goal string) (ActionResult, error) {
	ev := Event{SessionID: id, Action: "navigate", Class: "W", Goal: goal, URL: rawURL, Domain: RegistrableDomain(rawURL)}
	res, err := func() (ActionResult, error) {
		if err := s.cfg.URLPolicy(ctx, rawURL); err != nil {
			if _, lerr := s.lookup(id); lerr != nil {
				return ActionResult{}, lerr
			}
			return ActionResult{}, err
		}
		ss, unlock, err := s.beginWrite(id)
		if err != nil {
			return ActionResult{}, err
		}
		defer unlock()
		// The grant, the commit record and the dispatch all address this one page.
		targetID, clear := s.expectActive(id)
		defer clear()
		if err := s.requireGrant(id, ss, ev.Domain); err != nil {
			return ActionResult{}, err
		}
		a := actionRef{Kind: "navigate", URL: rawURL}
		if dec := ClassifyNavigation(rawURL); dec.Class == ClassCommit {
			return ActionResult{}, s.authorizeCommit(&ev, ss, a, platform.TargetInfo{Resolved: true}, dec, ev.Domain, targetID)
		}
		refund, err := s.spendBudget(true)
		if err != nil {
			return ActionResult{}, err
		}
		if err := s.beforeAction(&ev); err != nil {
			refund()
			return ActionResult{}, err
		}
		before := s.currentURL(id)
		_, nerr := s.cfg.Browser.Navigate(id, rawURL)
		clear()
		if nerr != nil {
			return ActionResult{}, nerr
		}
		res := s.settle(ctx, id, before)
		if rawURL != before {
			res.Navigated = true
		}
		return res, s.enforceLanding(ctx, id, ss, res)
	}()
	s.finish(ev, err)
	return res, err
}

// expectActive records the page this call is checked against, so the browser
// refuses the action if a different page is active when it is dispatched: the
// page that passed the checks is the page that gets the input. The returned
// function clears it, and the page id is returned so a commit can be recorded
// on that page; call clear as soon as the dispatch is done so the result can
// follow a popup the action opened.
func (s *Service) expectActive(id string) (targetID string, clear func()) {
	ex, ok := s.cfg.Browser.(interface{ ExpectTarget(id, target string) })
	if !ok {
		return "", func() {}
	}
	st, ok := s.cfg.Browser.SessionStatus(id)
	if !ok || st.ActiveTarget == "" {
		return "", func() {}
	}
	ex.ExpectTarget(id, st.ActiveTarget)
	return st.ActiveTarget, func() { ex.ExpectTarget(id, "") }
}

// Click clicks an element or a viewport point (W).
func (s *Service) Click(ctx context.Context, id, selector string, x, y *float64, goal string) (ActionResult, error) {
	ev := Event{SessionID: id, Action: "click", Class: "W", Goal: goal, Selector: selector}
	res, err := s.writeAction(ctx, &ev, actionRef{Kind: "click", Selector: selector, X: x, Y: y}, func() error {
		_, err := s.cfg.Browser.Click(id, selector, x, y)
		return err
	})
	s.finish(ev, err)
	return res, err
}

// Type inserts text into the focused element (W). Only its length is audited.
func (s *Service) Type(ctx context.Context, id, text, goal string) (ActionResult, error) {
	ev := Event{SessionID: id, Action: "type", Class: "W", Goal: goal, TextLen: len([]rune(text))}
	if strings.ContainsAny(text, "\r\n") {
		// A newline can send a message or submit a form, which is Enter, a
		// commit. Typing never carries it; use local_cobrowse_key Enter.
		s.finish(ev, ErrTypeNewline)
		return ActionResult{}, ErrTypeNewline
	}
	res, err := s.writeAction(ctx, &ev, actionRef{Kind: "type"}, func() error {
		_, err := s.cfg.Browser.Type(id, text)
		return err
	})
	s.finish(ev, err)
	return res, err
}

// TypeWith inserts into a selector target, or replaces the focused field's
// content when clear is set (W). The text itself is never audited.
func (s *Service) TypeWith(ctx context.Context, id, text, selector string, clear bool, goal string) (ActionResult, error) {
	ev := Event{SessionID: id, Action: "type", Class: "W", Goal: goal, Selector: selector, TextLen: len([]rune(text)), Cleared: clear}
	if strings.ContainsAny(text, "\r\n") {
		s.finish(ev, ErrTypeNewline)
		return ActionResult{}, ErrTypeNewline
	}
	if text == "" && !clear {
		s.finish(ev, platform.ErrTypeEmptyText)
		return ActionResult{}, platform.ErrTypeEmptyText
	}
	if len(selector) > platform.MaxCobrowseSelectorLen {
		s.finish(ev, platform.ErrSelectorTooLong)
		return ActionResult{}, platform.ErrSelectorTooLong
	}
	res, err := s.writeAction(ctx, &ev, actionRef{Kind: "type", Selector: selector, Clear: clear}, func() error {
		_, err := s.cfg.Browser.TypeWith(id, text, platform.TypeOptions{Selector: selector, Clear: clear})
		return err
	})
	s.finish(ev, err)
	return res, err
}

// Select chooses an option in a native select (W).
func (s *Service) Select(ctx context.Context, id, selector, value, label, goal string) (ActionResult, error) {
	ev := Event{SessionID: id, Action: "select", Class: "W", Goal: goal, Selector: selector}
	var picked platform.SelectResult
	res, err := s.writeAction(ctx, &ev, actionRef{Kind: "select", Selector: selector, Value: value, Label: label}, func() error {
		var err error
		picked, err = s.cfg.Browser.Select(id, selector, value, label)
		return err
	})
	res.Value, res.Label = picked.Value, picked.Label
	s.finish(ev, err)
	return res, err
}

// Key presses one key (W).
func (s *Service) Key(ctx context.Context, id, key, goal string) (ActionResult, error) {
	ev := Event{SessionID: id, Action: "key", Class: "W", Goal: goal}
	res, err := s.writeAction(ctx, &ev, actionRef{Kind: "key", Key: key}, func() error {
		_, err := s.cfg.Browser.Key(id, key)
		return err
	})
	s.finish(ev, err)
	return res, err
}

// KeyWith presses one key with a CDP modifier bitmask (W). A chord outside the
// allowlist is refused before any gate, so it costs no budget.
func (s *Service) KeyWith(ctx context.Context, id, key string, modifiers int, goal string) (ActionResult, error) {
	ev := Event{SessionID: id, Action: "key", Class: "W", Goal: goal, Modifiers: modifiers}
	if err := platform.CheckKeyChord(key, modifiers); err != nil {
		s.finish(ev, err)
		return ActionResult{}, err
	}
	res, err := s.writeAction(ctx, &ev, actionRef{Kind: "key", Key: key, Modifiers: modifiers}, func() error {
		_, err := s.cfg.Browser.KeyWith(id, key, modifiers)
		return err
	})
	s.finish(ev, err)
	return res, err
}

// Scroll scrolls at an element or point (W).
func (s *Service) Scroll(ctx context.Context, id, selector string, x, y *float64, dx, dy float64, goal string) (ActionResult, error) {
	ev := Event{SessionID: id, Action: "scroll", Class: "W", Goal: goal, Selector: selector}
	res, err := s.writeAction(ctx, &ev, actionRef{Kind: "scroll"}, func() error {
		_, err := s.cfg.Browser.Scroll(id, selector, x, y, dx, dy)
		return err
	})
	s.finish(ev, err)
	return res, err
}

// beforeAction records the pending event and stores its seq on ev, so the
// outcome record links back to it.
func (s *Service) beforeAction(ev *Event) error {
	if s.cfg.BeforeAction == nil {
		return nil
	}
	pending := *ev
	pending.Outcome = "pending"
	if pending.Agent == "" {
		pending.Agent = s.Agent()
	}
	seq, err := s.cfg.BeforeAction(pending)
	if err != nil {
		return err
	}
	ev.PendingSeq = seq
	return nil
}

// probe reads the target of an action.
func (s *Service) probe(id string, a actionRef) (platform.TargetInfo, error) {
	t, err := s.cfg.Browser.InspectTarget(id, platform.TargetProbe{Kind: a.Kind, Selector: a.Selector, X: a.X, Y: a.Y})
	if errors.Is(err, platform.ErrHandedOff) {
		return platform.TargetInfo{}, ErrHumanDriving
	}
	return t, err
}

// writeAction runs one scripted browser write under the session's write lock.
// Order: the user is not driving and no commit decision is pending; the page's
// domain has a live grant; the target is resolved and classified; a commit is
// recorded for the user and refused (it runs only when the user approves it,
// see ApproveCommit); otherwise the budgets are spent, the pending audit record
// is written, the target is probed again and, only if it is unchanged, the
// action is sent.
func (s *Service) writeAction(ctx context.Context, ev *Event, a actionRef, do func() error) (ActionResult, error) {
	id := ev.SessionID
	ss, unlock, err := s.beginWrite(id)
	if err != nil {
		return ActionResult{}, err
	}
	defer unlock()
	// Pin the page now. Its address gives the domain for the grant, the probe
	// reads it, a commit is recorded on it and the dispatch goes to it; if
	// another page became active in between, the browser refuses.
	targetID, clear := s.expectActive(id)
	defer clear()
	pageDomain := RegistrableDomain(s.currentURL(id))
	ev.Domain = pageDomain
	if err := s.requireGrant(id, ss, pageDomain); err != nil {
		return ActionResult{}, err
	}
	navigation := false
	classify := a.Kind != "scroll"
	var fp0 string
	var class0 Class
	if classify {
		t, err := s.probe(id, a)
		if errors.Is(err, ErrHumanDriving) || errors.Is(err, platform.ErrTargetChanged) {
			return ActionResult{}, err
		}
		if err != nil {
			// Fail closed: an action whose target cannot be read is a commit.
			t = platform.TargetInfo{Reason: "the page could not be inspected"}
		}
		// The page may have moved since the grant check: the probe's own
		// address is the authority for which domain the action lands on.
		if t.PageURL != "" {
			if d := RegistrableDomain(t.PageURL); d != pageDomain {
				pageDomain, ev.Domain = d, d
				if err := s.requireGrant(id, ss, d); err != nil {
					return ActionResult{}, err
				}
			}
		}
		dec := ClassifyRef(a, t)
		switch dec.Class {
		case ClassRefused:
			return ActionResult{}, refusal{fmt.Errorf("%w: %s", ErrTypeTargetRefused, dec.Reason)}
		case ClassNavigate:
			navigation = true
			if dec.Domain != pageDomain {
				if err := s.requireGrant(id, ss, dec.Domain); err != nil {
					return ActionResult{}, err
				}
			}
		case ClassCommit:
			return ActionResult{}, s.authorizeCommit(ev, ss, a, t, dec, pageDomain, targetID)
		}
		fp0, class0 = fingerprint(a, t), dec.Class
		// The Activity panel names the edited field; only the element's own
		// label is kept, never what was typed.
		if a.Kind == "type" && ev.Label == "" {
			ev.Label = sanitizeLabel(t.Name)
		}
	}
	// Any input can load a page through page script, even when the target is
	// classified as a fill, so a page-load slot is reserved under the lock
	// before dispatch. It is released below if nothing navigated (#2370).
	releaseNav, err := s.reservePageLoad()
	if err != nil {
		return ActionResult{}, err
	}
	// The slot is given back on every path that loads no page, including a
	// panic during dispatch. keepNav is set only where a page may have loaded
	// (#2394).
	keepNav := false
	defer func() {
		if !keepNav {
			releaseNav()
		}
	}()
	refund, err := s.spendBudget(false)
	if err != nil {
		return ActionResult{}, err
	}
	if err := s.beforeAction(ev); err != nil {
		refund()
		return ActionResult{}, err
	}
	if classify {
		// Re-probe immediately before dispatch: the action goes out only if
		// the target is exactly what was classified.
		t2, err := s.probe(id, a)
		if errors.Is(err, ErrHumanDriving) || errors.Is(err, platform.ErrTargetChanged) {
			return ActionResult{}, err
		}
		if err != nil || fingerprint(a, t2) != fp0 || ClassifyRef(a, t2).Class != class0 {
			return ActionResult{}, ErrPageChanged
		}
	}
	before := s.currentURL(id)
	derr := do()
	clear()
	if derr != nil {
		// The error still returns, so the audit and any refusal are exactly as
		// before; a partial result only adds what the action did (#1663).
		if res, ok := partialActionResult(derr); ok {
			// Something may have landed on a new page: apply the landing
			// policy and grant exactly as the normal path does, so a refused
			// or ungranted page is sent to about:blank.
			keepNav = navigation
			if res.Dispatched {
				if ps, perr := s.cfg.Browser.PageState(id); perr == nil && ps.URL != "" && ps.URL != before {
					res.URL, res.Navigated = ps.URL, true
					keepNav = true
					if lerr := s.enforceLanding(ctx, id, ss, res); lerr != nil {
						return res, errors.Join(derr, lerr)
					}
				}
			}
			keepNav = keepNav || res.Navigated
			return res, derr
		}
		return ActionResult{}, derr
	}
	res, err := s.finishReserved(ctx, id, ss, before)
	keepNav = navigation || res.Navigated
	return res, err
}

// authorizeCommit records a commit for the user and returns the refusal the
// agent sees: a sticky ErrCommitDenied for an action the user already
// declined, otherwise ErrCommitApprovalRequired. Only the action reference and
// its fingerprint are kept, never typed text; the action runs from
// ApproveCommit if and only if the user approves it.
func (s *Service) authorizeCommit(ev *Event, ss *session, a actionRef, t platform.TargetInfo, dec Decision, domain, targetID string) error {
	fp := fingerprint(a, t)
	label := sanitizeLabel(t.Name)
	now := s.cfg.Now()
	ev.Fingerprint, ev.Label = fp[:16], label
	s.mu.Lock()
	s.expireCommitLocked(ss, now)
	if ss.deniedFP[fp] {
		s.mu.Unlock()
		return ErrCommitDenied
	}
	pc := &pendingCommit{
		id: newCommitID(), fp: fp, ref: a, domain: domain, action: describeAction(a, t), label: label,
		reason: dec.Reason, requestedAt: now, rect: t.Rect, targetID: targetID,
		// A target that could not be read (probe error, unresolved, too large)
		// cannot be verified later either, so no approval of it is redeemable.
		unverifiable: a.Kind != "navigate" && (!t.Resolved || t.Oversized),
		tooLarge:     t.Oversized,
	}
	for _, file := range t.FormFiles {
		file.Field = sanitizeLabel(file.Field)
		var readable bool
		file.Name, readable = sanitizeFileName(file.Name)
		if !readable {
			pc.unverifiable = true
			pc.reason = "the file extension is too long to display safely"
		}
		file.Type = sanitizeLabel(file.Type)
		pc.files = append(pc.files, file)
	}
	ss.commit = pc
	ss.lastCommit, ss.result = "", nil
	s.notifyLocked()
	s.mu.Unlock()

	// The screenshot is the human's evidence of what is about to happen. It
	// stays in memory and is dropped with the request.
	if png, err := s.cfg.Browser.Screenshot(ss.id); err == nil {
		s.mu.Lock()
		if ss.commit == pc {
			pc.shot = png
		}
		s.mu.Unlock()
	}
	s.emit(Event{SessionID: ss.id, Action: "commit_prompt", Class: "W", Goal: ev.Goal, Domain: domain,
		Fingerprint: fp[:16], Label: label, Outcome: "asked"})
	s.attention(ss.id, "approval")
	return ErrCommitApprovalRequired
}

func newCommitID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// sanitizeLabel bounds a control's label and drops control characters before
// it reaches a card or the audit log.
func sanitizeLabel(s string) string {
	return truncRunes(cleanLabel(s), 80)
}

func cleanLabel(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		if unicode.IsControl(r) {
			b.WriteRune(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// Keep the final extension visible. An extension that cannot fit the bounded
// card is explicitly unreadable and cannot acquire executable approval.
func sanitizeFileName(s string) (string, bool) {
	s = cleanLabel(s)
	r := []rune(s)
	if len(r) <= 80 {
		return s, true
	}
	dot := strings.LastIndex(s, ".")
	if dot <= 0 {
		return truncRunes(s, 77), true
	}
	ext := []rune(s[dot:])
	if len(ext) > 77 {
		return "[filename unavailable: extension too long]", false
	}
	return string(r[:80-3-len(ext)]) + "..." + string(ext), true
}

// Extract reads an element's text and attributes, bounded (R).
func (s *Service) Extract(ctx context.Context, id, selector string, attrs []string, maxChars int, goal string) (platform.ExtractResult, error) {
	ev := Event{SessionID: id, Action: "extract", Class: "R", Goal: goal, Selector: selector}
	if maxChars <= 0 {
		maxChars = DefaultExtractChars
	}
	if maxChars > MaxExtractChars {
		maxChars = MaxExtractChars
	}
	var res platform.ExtractResult
	_, clear := s.expectActive(id)
	defer clear()
	err := s.gateRead(ctx, id)
	if err == nil {
		res, err = s.cfg.Browser.ExtractBounded(id, selector, attrs, maxChars)
	}
	s.finish(ev, err)
	return res, err
}

// Screenshot captures the viewport as base64 PNG (R).
func (s *Service) Screenshot(ctx context.Context, id, goal string) (string, error) {
	ev := Event{SessionID: id, Action: "screenshot", Class: "R", Goal: goal}
	var png string
	_, clear := s.expectActive(id)
	defer clear()
	err := s.gateRead(ctx, id)
	if err == nil {
		png, err = s.cfg.Browser.Screenshot(id)
	}
	s.finish(ev, err)
	return png, err
}

// SessionView is one session's status.
type SessionView struct {
	SessionID string `json:"session_id"`
	State     string `json:"state"`
	Driver    string `json:"driver"`
	URL       string `json:"url,omitempty"`
	Browser   string `json:"browser,omitempty"`
	Goal      string `json:"goal,omitempty"`
	StartedAt string `json:"started_at"`
	// FirstLoad is "pending" while the start URL has not replaced about:blank
	// (citadel-cli#1714); PendingOrigin is its origin only.
	FirstLoad     string `json:"first_load,omitempty"`
	PendingOrigin string `json:"pending_origin,omitempty"`
	// Domain is the registrable domain of the current page. Approval and
	// GrantExpiresAt describe that domain's grant; Grants lists them all.
	Domain   string `json:"domain,omitempty"`
	Approval string `json:"approval"`
	// ApprovalAsked is true while an agent write is waiting for an answer, and
	// AskedDomain is the domain it needs a grant for.
	ApprovalAsked  bool   `json:"approval_asked,omitempty"`
	AskedDomain    string `json:"asked_domain,omitempty"`
	GrantExpiresAt string `json:"grant_expires_at,omitempty"`
	// DeniedUntil is when an owner-wide deny on Domain ends, if one is active.
	DeniedUntil string      `json:"denied_until,omitempty"`
	Grants      []GrantView `json:"grants,omitempty"`
	// Commit is the send, post, submit or payment waiting for the user.
	Commit        *CommitView   `json:"commit,omitempty"`
	CommitResult  *CommitResult `json:"commit_result,omitempty"`
	HandoffSince  string        `json:"handoff_since,omitempty"`
	HandoffReason string        `json:"handoff_reason,omitempty"`
	Lifetime      string        `json:"lifetime"`
	// ActiveTarget and Targets list the session's open pages. A page opened by
	// the active page (a sign-in popup) is followed automatically, and closing
	// it returns to the opener. The agent's actions apply to the active page.
	ActiveTarget string       `json:"active_target,omitempty"`
	Targets      []TargetView `json:"targets,omitempty"`
	// Profile names the saved profile of a profile session. ProfileMode is
	// "locked", "unlocked", or "throwaway" (the user chose to run without
	// the saved profile).
	Profile     string `json:"profile,omitempty"`
	ProfileMode string `json:"profile_mode,omitempty"`
	// Unlocking is true while the user's unlock is starting the browser.
	Unlocking bool `json:"unlocking,omitempty"`
}

// TargetView is one open page of a session.
type TargetView struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	URL    string `json:"url,omitempty"`
	Active bool   `json:"active,omitempty"`
	// Refused: the policy refuses this page's address; it is open only so the
	// browser stays alive and every action on it is refused.
	Refused bool `json:"refused,omitempty"`
}

// GrantView is one live domain grant.
type GrantView struct {
	Domain          string `json:"domain"`
	ExpiresAt       string `json:"expires_at"`
	IdentityBearing bool   `json:"identity_bearing,omitempty"`
}

// redactWhileHuman reduces a URL to its origin. While the user drives, the
// path and query can carry one-time codes and tokens the agent must not see.
func redactWhileHuman(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/"
}

func (s *Service) agentViewLocked(ss *session, st platform.CobrowseSessionStatus, now time.Time) SessionView {
	v := s.viewLocked(ss, st, now)
	if st.Driver == platform.DriverHuman {
		redactAgentHumanView(&v)
	} else {
		dropAgentFileTimestamps(&v)
	}
	return v
}

// Human viewer evidence is not an agent observation while the human drives.
// viewLocked builds an independent card, so redaction leaves the viewer intact.
func redactAgentHumanView(v *SessionView) {
	v.URL = redactWhileHuman(v.URL)
	redactTargets(v.Targets)
	if v.Commit != nil {
		v.Commit.Files = nil
	}
}

// The agent never needs a file's modification time: the action fingerprint
// already binds it in the page. Keep the rest of the card for the agent and
// the full metadata for the human viewer.
func dropAgentFileTimestamps(v *SessionView) {
	if v.Commit == nil {
		return
	}
	for i := range v.Commit.Files {
		v.Commit.Files[i].LastModified = 0
	}
}

// redactTargets applies the human-driving redaction to every page: origin only,
// no title, since the path, query and title can carry one-time codes.
func redactTargets(ts []TargetView) {
	for i := range ts {
		ts[i].URL = redactWhileHuman(ts[i].URL)
		ts[i].Title = ""
	}
}

func (s *Service) viewLocked(ss *session, st platform.CobrowseSessionStatus, now time.Time) SessionView {
	v := SessionView{
		SessionID:     ss.id,
		State:         string(st.State),
		Driver:        string(st.Driver),
		URL:           st.URL,
		Browser:       st.Browser,
		Goal:          ss.goal,
		StartedAt:     ss.startedAt.UTC().Format(time.RFC3339),
		Lifetime:      LifetimePolicy,
		ApprovalAsked: ss.approvalAsked,
		FirstLoad:     st.FirstLoad,
		PendingOrigin: st.PendingOrigin,
	}
	v.Domain = RegistrableDomain(st.URL)
	if ss.approvalAsked {
		v.AskedDomain = ss.askedDomain
	}
	state, exp := s.grantEvalLocked(ss, v.Domain, now)
	v.Approval = state
	if state == "approved" {
		v.GrantExpiresAt = exp.UTC().Format(time.RFC3339)
	}
	if state == "denied" && !exp.IsZero() {
		v.DeniedUntil = exp.UTC().Format(time.RFC3339)
	}
	doms := make([]string, 0, len(ss.grants))
	for d := range ss.grants {
		doms = append(doms, d)
	}
	sort.Strings(doms)
	for _, d := range doms {
		if st2, e := s.grantEvalLocked(ss, d, now); st2 == "approved" {
			v.Grants = append(v.Grants, GrantView{Domain: d, ExpiresAt: e.UTC().Format(time.RFC3339), IdentityBearing: ss.humanDrove})
		}
	}
	if c := ss.commit; c != nil && now.Sub(c.requestedAt) < PendingCommitTTL {
		cv := &CommitView{Unverifiable: c.unverifiable, ID: c.id, Domain: c.domain, Action: c.action, Label: c.label, Reason: c.reason,
			RequestedAt: c.requestedAt.UTC().Format(time.RFC3339), HasShot: c.shot != ""}
		cv.Files = append([]platform.FormFile(nil), c.files...)
		if c.rect.W > 0 && c.rect.H > 0 {
			r := c.rect
			cv.Rect = &r
		}
		v.Commit = cv
	}
	if r := ss.result; r != nil {
		if at, err := time.Parse(time.RFC3339, r.At); err == nil && now.Sub(at) < 5*time.Minute {
			rc := *r
			v.CommitResult = &rc
		}
	}
	v.ActiveTarget = st.ActiveTarget
	for _, t := range st.Targets {
		v.Targets = append(v.Targets, TargetView{ID: t.ID, Title: t.Title, URL: t.URL, Active: t.Active, Refused: t.Refused})
	}
	if st.Driver == platform.DriverHuman && !ss.handoffAt.IsZero() {
		v.HandoffSince = ss.handoffAt.UTC().Format(time.RFC3339)
		v.HandoffReason = ss.handoffReason
	}
	if ss.profile != "" {
		v.Profile = ss.profile
		switch {
		case ss.locked:
			v.ProfileMode = StateLocked
			v.State = StateLocked
			v.Driver = ""
			v.URL = ss.startURL
			v.Unlocking = ss.unlocking
		case ss.throwaway:
			v.ProfileMode = "throwaway"
		default:
			v.ProfileMode = "unlocked"
		}
	}
	return v
}

// Status reports one session, or every session when id is empty (R).
func (s *Service) Status(ctx context.Context, id string) ([]SessionView, error) {
	ev := Event{SessionID: id, Action: "status", Class: "R"}
	out, err := s.status(id)
	s.finish(ev, err)
	return out, err
}

func (s *Service) status(id string) ([]SessionView, error) {
	if id != "" {
		if _, err := s.lookup(id); err != nil {
			return nil, err
		}
	} else if err := s.ensureOwner(); err != nil {
		return nil, err
	}
	views := s.Sessions(id)
	for i := range views {
		if views[i].Driver == string(platform.DriverHuman) {
			redactAgentHumanView(&views[i])
		} else {
			dropAgentFileTimestamps(&views[i])
		}
	}
	return views, nil
}

// Sessions returns session views without auditing; the viewer uses it.
func (s *Service) Sessions(id string) []SessionView {
	s.mu.Lock()
	ids := make([]string, 0, len(s.sessions))
	for sid := range s.sessions {
		if id == "" || sid == id {
			ids = append(ids, sid)
		}
	}
	s.mu.Unlock()
	sort.Strings(ids)
	out := make([]SessionView, 0, len(ids))
	now := s.cfg.Now()
	for _, sid := range ids {
		st, live := s.cfg.Browser.SessionStatus(sid)
		s.mu.Lock()
		if ss, ok := s.sessions[sid]; ok && (live || ss.locked) {
			// A locked session has no browser yet; viewLocked fills in its state.
			out = append(out, s.viewLocked(ss, st, now))
		}
		s.mu.Unlock()
	}
	return out
}

// Handoff hands the browser to the user (L). The agent is then refused every
// browser action until the user hands back.
func (s *Service) Handoff(ctx context.Context, id, reason, goal string) (SessionView, error) {
	ev := Event{SessionID: id, Action: "handoff", Class: "L", Goal: goal}
	v, err := s.setDriver(id, true, reason)
	s.finish(ev, err)
	if err == nil {
		s.attention(id, "handoff")
	}
	return v, err
}

// ErrOnlyUserHandsBack refuses an agent resume while the user has control: a
// prompt-injected agent must not take the browser back mid-login.
var ErrOnlyUserHandsBack = errors.New("only_user_hands_back: the user has control and is the only one who can hand it back (Hand back to agent in the Citadel viewer); call local_cobrowse_wait with until=resumed")

// Resume reports whether control is back with the agent (L). The agent can no
// longer take control back itself; it is refused while the user drives.
func (s *Service) Resume(ctx context.Context, id string) (SessionView, error) {
	ev := Event{SessionID: id, Action: "resume", Class: "L"}
	v, err := func() (SessionView, error) {
		ss, err := s.lookup(id)
		if err != nil {
			return SessionView{}, err
		}
		// The check and the resume are one step under the session's driver lock,
		// so a resume cannot take the browser back from a user whose control
		// landed in between (citadel-cli#1583).
		ss.driverMu.Lock()
		defer ss.driverMu.Unlock()
		if s.humanDriving(id) {
			return SessionView{}, ErrOnlyUserHandsBack
		}
		return s.setDriverLocked(ss, id, false, "")
	}()
	s.finish(ev, err)
	return v, err
}

func (s *Service) setDriver(id string, human bool, reason string) (SessionView, error) {
	return s.setDriverFor(id, human, reason, false)
}

func (s *Service) setDriverFor(id string, human bool, reason string, humanSafety bool) (SessionView, error) {
	ss, err := s.lookupFor(id, humanSafety)
	if err != nil {
		return SessionView{}, err
	}
	// Serialized against a resume, so the two handovers cannot interleave.
	ss.driverMu.Lock()
	defer ss.driverMu.Unlock()
	return s.setDriverLocked(ss, id, human, reason)
}

// setDriverLocked runs the handover. The caller holds ss.driverMu.
func (s *Service) setDriverLocked(ss *session, id string, human bool, reason string) (SessionView, error) {
	var err error
	if s.isLocked(ss) {
		return SessionView{}, ErrSessionLocked
	}
	var st platform.CobrowseSessionStatus
	// A human driving a page is the identity boundary (D4): whatever they do
	// there, the page may now act as them.
	if human {
		s.markIdentity(ss)
		st, err = s.cfg.Browser.Handoff(id)
	} else {
		st, err = s.cfg.Browser.Resume(id)
	}
	if err != nil {
		return SessionView{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// The page is about to change under the user's hands: an unanswered or
	// unused commit approval no longer describes it.
	if ss.commit != nil {
		s.resolveCommitLocked(ss, ss.commit, "expired", "you took control, so it was not executed", s.cfg.Now())
	}
	if human {
		if ss.handoffAt.IsZero() {
			ss.handoffAt = s.cfg.Now()
		}
		ss.handoffReason = strings.TrimSpace(reason)
	} else {
		ss.handoffAt = time.Time{}
		ss.handoffReason = ""
	}
	s.notifyLocked()
	return s.agentViewLocked(ss, st, s.cfg.Now()), nil
}

// markIdentity records that a human has driven the session.
func (s *Service) markIdentity(ss *session) {
	s.mu.Lock()
	ss.humanDrove = true
	s.mu.Unlock()
}

// Stop ends a session and deletes its throwaway profile (L).
func (s *Service) Stop(ctx context.Context, id string) error {
	ev := Event{SessionID: id, Action: "stop", Class: "L"}
	err := s.stop(id, "stopped by the agent")
	s.finish(ev, err)
	return err
}

func (s *Service) stop(id, reason string) error { return s.stopFor(id, reason, false) }

func (s *Service) stopFor(id, reason string, humanSafety bool) error {
	if _, err := s.lookupFor(id, humanSafety); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.sessions, id)
	s.notifyLocked()
	s.mu.Unlock()
	return s.cfg.Browser.Stop(id)
}

// Close stops every session. The owner calls it on exit.
func (s *Service) Close() error {
	s.mu.Lock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.sessions = map[string]*session{}
	s.notifyLocked()
	s.mu.Unlock()
	// Stop each session on its own so a failure (a saved profile that could
	// not be sealed, or whose decrypted copy could not be removed) is audited
	// against that session and returned, never dropped.
	var errs []error
	for _, id := range ids {
		ev := Event{SessionID: id, Action: "stop", Class: "L", Outcome: "stopped_owner_exit"}
		if err := s.cfg.Browser.Stop(id); err != nil {
			ev.Outcome, ev.Error = "error", err.Error()
			errs = append(errs, fmt.Errorf("session %s: %w", id, err))
		}
		s.emit(ev)
	}
	if err := s.cfg.Browser.StopAll(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// WaitResult is local_cobrowse_wait's result.
type WaitResult struct {
	SessionID string `json:"session_id"`
	Until     string `json:"until"`
	Satisfied bool   `json:"satisfied"`
	// StillWaiting is true when the timeout passed; call again to keep waiting.
	StillWaiting bool   `json:"still_waiting"`
	State        string `json:"state"`
	Detail       string `json:"detail,omitempty"`
}

// Wait long-polls until the condition holds, a terminal answer arrives (denied,
// revoked, session ended), or timeout (capped at MaxWait) passes.
func (s *Service) Wait(ctx context.Context, id, until string, timeout time.Duration) (WaitResult, error) {
	ev := Event{SessionID: id, Action: "wait", Class: "L"}
	res, err := s.wait(ctx, id, until, timeout)
	if err == nil {
		ev.Outcome = res.State
	}
	s.finish(ev, err)
	return res, err
}

func (s *Service) wait(ctx context.Context, id, until string, timeout time.Duration) (WaitResult, error) {
	until = strings.ToLower(strings.TrimSpace(until))
	switch until {
	case "approved", "unlocked", "resumed", "commit":
	default:
		return WaitResult{}, fmt.Errorf("until must be approved, unlocked or resumed")
	}
	if timeout <= 0 || timeout > MaxWait {
		timeout = MaxWait
	}
	if _, err := s.lookup(id); err != nil {
		return WaitResult{}, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	res := WaitResult{SessionID: id, Until: until}
	for {
		s.mu.Lock()
		ss, ok := s.sessions[id]
		changed := s.changed
		var gstate, lastCommit string
		var commitPending bool
		var locked, throwaway bool
		if ok {
			locked, throwaway = ss.locked, ss.throwaway
			s.expireCommitLocked(ss, s.cfg.Now())
			dom := ss.askedDomain
			if dom == "" {
				if cur, live := s.cfg.Browser.SessionStatus(id); live {
					dom = RegistrableDomain(cur.URL)
				}
			}
			gstate, _ = s.grantEvalLocked(ss, dom, s.cfg.Now())
			lastCommit, commitPending = ss.lastCommit, ss.commit != nil
		}
		s.mu.Unlock()
		if !ok {
			res.State, res.Detail = "ended", "the session ended"
			return res, nil
		}
		if locked {
			// No browser yet: every condition waits for the user's unlock.
			select {
			case <-changed:
				continue
			case <-timer.C:
				res.State, res.StillWaiting = StateLocked, true
				res.Detail = "the user has not unlocked the saved profile yet; call again to keep waiting"
				return res, nil
			case <-ctx.Done():
				res.State, res.StillWaiting = StateLocked, true
				return res, nil
			}
		}
		st, live := s.cfg.Browser.SessionStatus(id)
		if !live || st.State == platform.SessionExited {
			res.State, res.Detail = "ended", "the browser exited"
			return res, nil
		}
		switch until {
		case "approved":
			switch gstate {
			case "denied", "revoked":
				res.State = gstate
				return res, nil
			case "approved":
				res.State, res.Satisfied = "approved", true
				return res, nil
			}
		case "commit":
			if !commitPending {
				if lastCommit == "" {
					lastCommit = "none"
				}
				res.State, res.Satisfied = lastCommit, true
				return res, nil
			}
		case "resumed":
			if st.Driver != platform.DriverHuman {
				res.State, res.Satisfied = "resumed", true
				return res, nil
			}
		case "unlocked":
			// A throwaway session never had a lock; a profile session reaches
			// here only after the user unlocked it or chose a throwaway.
			res.State, res.Satisfied = "unlocked", true
			if throwaway {
				res.Detail = "the user chose to continue without the saved profile, so this session starts logged out and nothing is saved"
			}
			return res, nil
		}
		select {
		case <-changed:
		case <-timer.C:
			res.State, res.StillWaiting = "waiting", true
			return res, nil
		case <-ctx.Done():
			res.State, res.StillWaiting = "waiting", true
			return res, nil
		}
	}
}

// RecordRefusal records a call refused before it reached the service, such as
// malformed tool arguments, so every refusal is audited.
func (s *Service) RecordRefusal(sessionID, action, class string, err error) {
	if err == nil {
		return
	}
	s.emit(Event{SessionID: sessionID, Action: action, Class: class, Outcome: "refused", Error: err.Error()})
}

// --- Human side. Only the local viewer calls these; they are never reachable
// through the MCP tool path.

// Approve grants AI writes on the domain the agent last asked about (or, if
// none, the current page's domain) for d. The viewer names the domain with
// ApproveDomain; this form exists for callers that only know the session.
func (s *Service) Approve(id string, d time.Duration) error { return s.ApproveDomain(id, "", d) }

// ApproveDomain grants AI fill and navigate actions on one registrable domain
// for d: the default when d <= 0, never more than the maximum, and on an
// identity-bearing domain never more than the identity cap (D3, D4). It never
// covers a commit action (D1).
func (s *Service) ApproveDomain(id, domain string, d time.Duration) error {
	if domain == UnknownDomain {
		return ErrUnknownPage
	}
	return s.setGrant(id, "approve", domain, func(ss *session, dom string, now time.Time) {
		if d <= 0 {
			d = s.cfg.GrantDuration
		}
		if d > s.cfg.MaxGrantDuration {
			d = s.cfg.MaxGrantDuration
		}
		if ss.humanDrove && d > s.cfg.IdentityGrantDuration {
			d = s.cfg.IdentityGrantDuration
		}
		delete(s.denies, dom)
		ss.grants[dom] = &grantState{approvedAt: now, expires: now.Add(d), lastUsed: now}
	}, true)
}

// Deny refuses AI writes on the domain the agent last asked about.
func (s *Service) Deny(id string) error { return s.DenyDomain(id, "") }

// DenyDomain refuses AI writes on the named domain. The viewer sends the
// domain the approval card shows, so a page switch between the card appearing
// and the click cannot misdirect the deny (citadel-cli#2070).
func (s *Service) DenyDomain(id, domain string) error {
	return s.setGrant(id, "deny", domain, func(ss *session, dom string, _ time.Time) {
		ss.grants[dom] = &grantState{denied: true}
	}, true)
}

// AskAgain lifts a deny on the domain the agent last asked about (or the
// current page's) so the agent's next write asks for approval again. It is a
// human-only viewer action and grants nothing by itself.
func (s *Service) AskAgain(id, domain string) error {
	if domain == UnknownDomain {
		return ErrUnknownPage
	}
	s.mu.Lock()
	ss, ok := s.sessions[id]
	if ok && domain == "" {
		domain = ss.askedDomain
	}
	s.mu.Unlock()
	if ok && domain == "" {
		if st, live := s.cfg.Browser.SessionStatus(id); live {
			domain = RegistrableDomain(st.URL)
		}
	}
	s.mu.Lock()
	ss, ok = s.sessions[id]
	if ok {
		if domain != "" && domain != UnknownDomain {
			delete(s.denies, domain)
			if g := ss.grants[domain]; g != nil && g.denied {
				delete(ss.grants, domain)
			}
		}
		ss.approvalAsked = false
		ss.askedDomain = ""
		s.notifyLocked()
	}
	s.mu.Unlock()
	ev := Event{SessionID: id, Action: "ask-again", Class: "H", Domain: domain}
	if !ok {
		s.finish(ev, ErrNoSession)
		return ErrNoSession
	}
	s.finish(ev, nil)
	return nil
}

// Revoke withdraws every grant in the session and any approved commit.
func (s *Service) Revoke(id string) error {
	return s.setGrant(id, "revoke", "", func(ss *session, _ string, _ time.Time) {
		for _, g := range ss.grants {
			if !g.denied {
				*g = grantState{revoked: true}
			}
		}
		if ss.commit != nil {
			s.resolveCommitLocked(ss, ss.commit, "revoked", "approvals were revoked, so it was not executed", s.cfg.Now())
		}
	}, false)
}

// setGrant applies a human consent change. domain "" means the domain asked
// about, else the current page's.
func (s *Service) setGrant(id, action, domain string, f func(*session, string, time.Time), perDomain bool) error {
	s.mu.Lock()
	ss, ok := s.sessions[id]
	dom := domain
	if ok && perDomain && dom == "" {
		dom = ss.askedDomain
	}
	s.mu.Unlock()
	if ok && perDomain && dom == "" {
		if st, live := s.cfg.Browser.SessionStatus(id); live {
			dom = RegistrableDomain(st.URL)
		}
	}
	s.mu.Lock()
	ss, ok = s.sessions[id]
	if ok {
		now := s.cfg.Now()
		f(ss, dom, now)
		if action == "deny" && dom != "" && !nonWebDomain(dom) {
			s.denies[dom] = now.Add(s.cfg.DenyCooldown)
		}
		ss.approvalAsked = false
		ss.askedDomain = ""
		s.notifyLocked()
	}
	s.mu.Unlock()
	ev := Event{SessionID: id, Action: action, Class: "H", Domain: dom}
	if !ok {
		s.finish(ev, ErrNoSession)
		return ErrNoSession
	}
	s.finish(ev, nil)
	return nil
}

// ApproveCommit approves the one pending send, post, submit, payment or
// destructive address, named by the id the viewer showed (so an answer to a
// stale card cannot approve a newer action), and runs it (aceteam#13687 D5).
// It holds the session's write lock throughout: it probes the live target
// again, requires the fingerprint to equal the approved one, and only then
// spends the budgets, writes the pending audit record and dispatches. If the
// page changed it does not execute and says so on the card. A budget or audit
// failure leaves the request pending, so the approval is not lost.
func (s *Service) ApproveCommit(ctx context.Context, id, commitID string) error {
	s.mu.Lock()
	ss, ok := s.sessions[id]
	s.mu.Unlock()
	if !ok {
		s.finish(Event{SessionID: id, Action: "approve_commit", Class: "H"}, ErrNoSession)
		return ErrNoSession
	}
	ss.wmu.Lock()
	defer ss.wmu.Unlock()

	s.mu.Lock()
	s.expireCommitLocked(ss, s.cfg.Now())
	pc := ss.commit
	s.mu.Unlock()
	if pc == nil || pc.id != commitID {
		s.finish(Event{SessionID: id, Action: "approve_commit", Class: "H"}, ErrNoPendingCommit)
		return ErrNoPendingCommit
	}
	hev := Event{SessionID: id, Action: "approve_commit", Class: "H", Domain: pc.domain, Fingerprint: pc.fp[:16], Label: pc.label}
	resolve := func(state, detail string) {
		s.mu.Lock()
		if ss.commit == pc {
			s.resolveCommitLocked(ss, pc, state, detail, s.cfg.Now())
		}
		s.mu.Unlock()
	}
	if s.humanDriving(id) {
		s.finish(hev, ErrHumanDriving)
		return ErrHumanDriving
	}
	a := pc.ref
	// The re-probe, the grant and the dispatch all go to the page the commit was
	// recorded on. If that page is gone or no longer active, it is "changed".
	clear := func() {}
	if ex, ok := s.cfg.Browser.(interface{ ExpectTarget(id, target string) }); ok && pc.targetID != "" {
		ex.ExpectTarget(id, pc.targetID)
		clear = func() { ex.ExpectTarget(id, "") }
	}
	defer clear()
	moved := false
	if pc.targetID != "" {
		if _, err := s.cfg.Browser.PageState(id); errors.Is(err, platform.ErrTargetChanged) {
			moved = true
		}
	}
	t := platform.TargetInfo{Resolved: true}
	var probeErr error
	if a.Kind != "navigate" && !moved {
		if t, probeErr = s.probe(id, a); probeErr != nil {
			if errors.Is(probeErr, platform.ErrTargetChanged) {
				moved = true
			}
			t = platform.TargetInfo{Reason: "the page could not be inspected"}
		}
	}
	if moved {
		// The page the commit was recorded on is gone or no longer active.
		resolve("changed", "the page changed, so it was not executed; the agent will ask again")
		hev.Outcome = "page_changed"
		s.emit(hev)
		return nil
	}
	if pc.unverifiable {
		resolve("failed", "Citadel could not verify this target, so it was not done; do it yourself")
		if pc.tooLarge {
			s.finish(hev, ErrTargetTooLarge)
			return ErrTargetTooLarge
		}
		s.finish(hev, ErrTargetUnverifiable)
		return ErrTargetUnverifiable
	}
	if a.Kind != "navigate" && (probeErr != nil || !t.Resolved) {
		resolve("failed", "the target could not be verified when you approved, so it was not done; do it yourself")
		s.finish(hev, ErrTargetUnverifiable)
		return ErrTargetUnverifiable
	}
	if t.Oversized {
		// Content that cannot be hashed in full cannot be bound, so no approval
		// of it is ever redeemable.
		resolve("failed", "the form or message is too large to verify, so it was not executed")
		s.finish(hev, ErrTargetTooLarge)
		return ErrTargetTooLarge
	}
	if fingerprint(a, t) != pc.fp {
		resolve("changed", "the page changed, so it was not executed; the agent will ask again")
		hev.Outcome = "page_changed"
		s.emit(hev)
		return nil
	}
	if err := s.requireGrant(id, ss, pc.domain); err != nil {
		resolve("failed", "the approval for this site is no longer valid, so it was not executed")
		s.finish(hev, err)
		return err
	}
	ev := Event{SessionID: id, Action: a.Kind, Class: "W", Selector: a.Selector, URL: a.URL,
		Domain: pc.domain, Fingerprint: pc.fp[:16], Label: pc.label, Modifiers: a.Modifiers}
	refund, err := s.spendBudget(a.Kind == "navigate")
	if err != nil {
		s.finish(hev, err)
		return err
	}
	if err := s.beforeAction(&ev); err != nil {
		refund()
		s.finish(hev, err)
		return err
	}
	before := s.currentURL(id)
	beforeDoc := ""
	if ps, err := s.cfg.Browser.PageState(id); err == nil {
		beforeDoc = ps.DocID
	}
	beforeTargets, beforeTargetsOK := s.targetIDs(id)
	derr := s.dispatchCommit(id, a)
	clear()
	if errors.Is(derr, platform.ErrTargetChanged) {
		resolve("changed", "the page changed, so it was not executed; the agent will ask again")
		hev.Outcome = "page_changed"
		s.emit(hev)
		return nil
	}
	var settled ActionResult
	if derr == nil {
		settled, derr = s.finishAfter(ctx, id, ss, before, a.Kind == "navigate", beforeDoc)
	}
	// A link activation that shows no sign of having landed is not "done".
	// Dispatch alone does not prove it (covered, outside the viewport,
	// swallowed by the page); decide before the W record is written so both
	// records agree.
	unseen := derr == nil && (a.Kind == "click" || (a.Kind == "key" && (isEnter(a.Key) || isSpace(a.Key)))) && t.Href != "" &&
		!settled.Navigated && !(beforeTargetsOK && s.hasNewTarget(id, beforeTargets))
	if unseen {
		ev.Outcome = "unconfirmed"
	}
	s.finish(ev, derr)
	if _, partial := partialActionResult(derr); partial {
		// Dispatched, then timed out or broke: it may have been done. Telling
		// the user it failed invites a second approval and a double submit.
		resolve("unconfirmed", "it may have been done; check the page before asking again")
		hev.Outcome = "unconfirmed"
		s.emit(hev)
		return nil
	}
	if derr != nil {
		resolve("failed", "the action did not complete: "+truncRunes(derr.Error(), 120))
		hev.Outcome = "error"
		s.emit(hev)
		return nil
	}
	if unseen {
		resolve("unconfirmed", "no navigation was seen within the settle window; check the page before asking again")
		hev.Outcome = "unconfirmed"
		s.emit(hev)
		return nil
	}
	resolve("executed", "approved and done")
	hev.Outcome = "ok"
	s.emit(hev)
	return nil
}

// targetIDs lists the session's open page ids. ok is false when the list is
// unknown (a failed target sync reports none, and a tracking session always
// has at least one page), so the caller must not treat it as "no pages".
func (s *Service) targetIDs(id string) (map[string]bool, bool) {
	out := map[string]bool{}
	if st, ok := s.cfg.Browser.SessionStatus(id); ok {
		for _, t := range st.Targets {
			out[t.ID] = true
		}
	}
	return out, len(out) > 0
}

// hasNewTarget reports whether a page opened that was not there before. The
// caller must have a known (ok) before set.
func (s *Service) hasNewTarget(id string, before map[string]bool) bool {
	now, _ := s.targetIDs(id)
	for t := range now {
		if !before[t] {
			return true
		}
	}
	return false
}

// dispatchCommit sends an approved action to the browser.
func (s *Service) dispatchCommit(id string, a actionRef) error {
	var err error
	switch a.Kind {
	case "click":
		_, err = s.cfg.Browser.Click(id, a.Selector, a.X, a.Y)
	case "key":
		_, err = s.cfg.Browser.KeyWith(id, a.Key, a.Modifiers)
	case "select":
		_, err = s.cfg.Browser.Select(id, a.Selector, a.Value, a.Label)
	case "navigate":
		_, err = s.cfg.Browser.Navigate(id, a.URL)
	default:
		err = fmt.Errorf("unknown action %q", a.Kind)
	}
	return err
}

// DenyCommit declines the pending commit; the same action is then refused for
// the rest of the session.
func (s *Service) DenyCommit(id, commitID string) error {
	s.mu.Lock()
	ss, ok := s.sessions[id]
	s.mu.Unlock()
	if !ok {
		s.finish(Event{SessionID: id, Action: "deny_commit", Class: "H"}, ErrNoSession)
		return ErrNoSession
	}
	ss.wmu.Lock()
	defer ss.wmu.Unlock()
	s.mu.Lock()
	s.expireCommitLocked(ss, s.cfg.Now())
	pc := ss.commit
	var err error
	if pc == nil || pc.id != commitID {
		err = ErrNoPendingCommit
	} else {
		ss.deniedFP[pc.fp] = true
		s.resolveCommitLocked(ss, pc, "denied", "you declined it", s.cfg.Now())
	}
	s.mu.Unlock()
	ev := Event{SessionID: id, Action: "deny_commit", Class: "H"}
	if pc != nil {
		ev.Domain, ev.Fingerprint, ev.Label = pc.domain, pc.fp[:16], pc.label
	}
	s.finish(ev, err)
	return err
}

// CommitShot returns the pending commit's screenshot (base64 PNG) and target
// box for the viewer's approval card. ok is false when it is not (or no
// longer) the pending request.
func (s *Service) CommitShot(id, commitID string) (png string, rect Rect, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss, found := s.sessions[id]
	if !found || ss.commit == nil || ss.commit.id != commitID || ss.commit.shot == "" {
		return "", Rect{}, false
	}
	return ss.commit.shot, ss.commit.rect, true
}

// HumanTakeControl gives the user the browser (viewer "Take control").
func (s *Service) HumanTakeControl(id string) error {
	_, err := s.setDriverFor(id, true, "taken by the user", true)
	s.finish(Event{SessionID: id, Action: "take_control", Class: "H"}, err)
	return err
}

// HumanHandBack returns the browser to the agent (viewer "Hand back").
func (s *Service) HumanHandBack(id string) error {
	if ss, err := s.lookup(id); err == nil {
		s.markIdentity(ss) // the human drove until now
	}
	_, err := s.setDriver(id, false, "")
	s.finish(Event{SessionID: id, Action: "hand_back", Class: "H"}, err)
	return err
}

// HumanStop ends a session from the viewer.
func (s *Service) HumanStop(id string) error {
	err := s.stopFor(id, "stopped by the user", true)
	s.finish(Event{SessionID: id, Action: "stop", Class: "H"}, err)
	return err
}

// HumanNavigate opens url while the user drives. The user's own typed address
// is in-the-moment consent, but the address filter still applies.
func (s *Service) HumanNavigate(ctx context.Context, id, url string) error {
	ev := Event{SessionID: id, Action: "navigate", Class: "H", URL: url}
	err := func() error {
		ss, err := s.lookup(id)
		if err != nil {
			return err
		}
		if s.isLocked(ss) {
			return ErrSessionLocked
		}
		if !s.humanDriving(id) {
			return fmt.Errorf("take control before typing an address")
		}
		if err := s.cfg.URLPolicy(ctx, url); err != nil {
			return err
		}
		_, err = s.cfg.Browser.NavigateAsHuman(id, url)
		if err == nil {
			s.markIdentity(ss)
		}
		return err
	}()
	s.finish(ev, err)
	return err
}

// TargetPolicy is the check every page a session opens must pass, the same
// address filter that applies to navigation. A popup or new tab to a refused
// address is closed (and the egress guard still blocks its connections).
func (s *Service) TargetPolicy() func(ctx context.Context, rawURL string) error {
	return s.cfg.URLPolicy
}

// RecordTargetEvent audits a page event. "target_closed" and "target_refused"
// are Citadel's own doing (class B, actor citadel); "target_switch" and
// "target_close" are the user choosing a page in the viewer (class H).
func (s *Service) RecordTargetEvent(sessionID, action, rawURL string, reason error) {
	ev := Event{SessionID: sessionID, Action: action, URL: rawURL, Error: errString(reason)}
	switch action {
	case "target_switch", "target_close":
		ev.Class, ev.Outcome = "H", "ok"
	case "target_refused":
		ev.Class, ev.Outcome = "B", "left_open"
	default:
		ev.Class, ev.Outcome = "B", "closed"
	}
	s.emit(ev)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ProfileVault reports the profile store's passphrase state for the viewer.
// ok is false when this process has no profile store.
func (s *Service) ProfileVault() (state ProfileVaultState, ok bool, err error) {
	if s.cfg.Profiles == nil {
		return ProfileVaultState{}, false, nil
	}
	state, err = s.cfg.Profiles.State()
	return state, true, err
}

// ErrUnlockInProgress refuses a second unlock while one is starting the browser.
var ErrUnlockInProgress = errors.New("an unlock is already in progress for this session")

// ErrNotLocked refuses an unlock of a session that is not locked.
var ErrNotLocked = errors.New("this session is not locked")

// ErrPassphraseAlreadySet refuses setup when a passphrase exists; the user
// unlocks with it instead.
var ErrPassphraseAlreadySet = errors.New("a passphrase is already set on this computer; enter it to unlock")

// HumanUnlock opens the session's saved profile with the user's passphrase and
// starts the browser on it (viewer "Unlock"). The passphrase goes to the store
// and nowhere else: it is not kept, audited or returned.
func (s *Service) HumanUnlock(ctx context.Context, id, passphrase string) error {
	ev := Event{SessionID: id, Action: "unlock", Class: "H"}
	err := s.unlock(ctx, id, func(name string) (platform.SessionProfile, error) {
		return s.cfg.Profiles.Open(name, passphrase)
	})
	s.finish(ev, err)
	return err
}

// HumanSetupAndUnlock creates the profile store's passphrase, then unlocks the
// session with it (viewer "Create passphrase"). It refuses when a passphrase is
// already set, so setup can never replace an existing one.
func (s *Service) HumanSetupAndUnlock(ctx context.Context, id, passphrase string, ackDataLoss bool) error {
	ev := Event{SessionID: id, Action: "set_passphrase", Class: "H"}
	err := func() error {
		if s.cfg.Profiles == nil {
			return ErrProfilesUnavailable
		}
		ss, err := s.lookup(id)
		if err != nil {
			return err
		}
		if !s.isLocked(ss) {
			return refusal{ErrNotLocked}
		}
		st, err := s.cfg.Profiles.State()
		if err != nil {
			return err
		}
		if st.Configured {
			return refusal{ErrPassphraseAlreadySet}
		}
		if err := s.cfg.Profiles.SetPassphrase(passphrase, ackDataLoss); err != nil {
			return refusal{err}
		}
		return nil
	}()
	s.finish(ev, err)
	if err != nil {
		return err
	}
	return s.HumanUnlock(ctx, id, passphrase)
}

// HumanUseThrowaway starts a locked session without its saved profile, as a
// throwaway session (viewer "Continue without saved logins"). Only the user can
// choose this; a profile session never falls back silently.
func (s *Service) HumanUseThrowaway(ctx context.Context, id string) error {
	ev := Event{SessionID: id, Action: "use_throwaway", Class: "H"}
	err := s.unlock(ctx, id, nil)
	s.finish(ev, err)
	return err
}

// unlock starts the browser for a locked session. open returns the unlocked
// profile; nil open means a throwaway session. Neither the store's key
// derivation nor the browser launch runs under s.mu.
func (s *Service) unlock(ctx context.Context, id string, open func(name string) (platform.SessionProfile, error)) error {
	if open != nil && s.cfg.Profiles == nil {
		return ErrProfilesUnavailable
	}
	ss, err := s.lookup(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	switch {
	case !ss.locked:
		s.mu.Unlock()
		return refusal{ErrNotLocked}
	case ss.unlocking:
		s.mu.Unlock()
		return refusal{ErrUnlockInProgress}
	}
	ss.unlocking = true
	name, startURL := ss.profile, ss.startURL
	s.notifyLocked()
	s.mu.Unlock()
	fail := func(err error) error {
		s.mu.Lock()
		ss.unlocking = false
		s.notifyLocked()
		s.mu.Unlock()
		return err
	}

	var prof platform.SessionProfile
	if open != nil {
		p, err := open(name)
		if err != nil {
			return fail(refusal{err})
		}
		prof = p
	}
	// Ownership of prof passes to the browser, which Closes it on every path.
	st, err := s.cfg.Browser.StartSessionWithID(id, startURL, prof)
	if err != nil {
		return fail(err)
	}
	now := s.cfg.Now()
	s.mu.Lock()
	if s.sessions[id] != ss {
		// Stopped (or the owner closed) while the browser was starting.
		s.mu.Unlock()
		_ = s.cfg.Browser.Stop(id)
		return fmt.Errorf("%w %q: it was stopped while unlocking", ErrNoSession, id)
	}
	ss.locked, ss.unlocking, ss.throwaway = false, false, open == nil
	ss.lastActive = now
	if startURL != "about:blank" {
		s.navs = append(pruneBefore(s.navs, now.Add(-time.Hour)), now)
	}
	s.notifyLocked()
	s.mu.Unlock()
	if _, _, err := s.afterLaunch(ctx, st, startURL); err != nil {
		return err
	}
	return nil
}
