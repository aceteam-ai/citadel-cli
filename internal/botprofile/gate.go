package botprofile

import (
	"errors"
	"path/filepath"
	"strings"
	"time"
)

// This file is the opener gate (slice C4 of aceteam-ai/citadel-cli#1757). A bot
// profile is unattended (see botprofile.go), so opening one is authorized by
// the purpose of the job, not by a human typing a passphrase. Only two
// purposes open a profile today:
//
//   - MEETING_JOIN, whose payload must name the identity the profile belongs to;
//   - a bot_sign_in session, created once for a human owner/admin, which refuses
//     every agent action and expires after a short, capped lifetime. Only code
//     in this package can mint one (newSignInSession is unexported), so the
//     human sign-in entry point, when it lands, must live here and be its only
//     caller.
//
// bot_probe is reserved but refused: it opens nothing until the probe
// (aceteam-ai/citadel-cli#1763) supplies evidence bound to the identity.
//
// Everything else, including the generic co-browse surfaces, is refused with
// ErrBotProfileRestricted. The gate is evidence-based: every decision reads a
// field the caller cannot merely assert as a boolean (the job's identity id, or
// a live SignInSession).

// Purpose is why a caller wants a bot profile.
type Purpose string

const (
	// PurposeMeetingJoin is an authorized MEETING_JOIN job. The job payload must
	// name the identity (OpenRequest.JobIdentityID) and it must match. The
	// production caller must fill JobIdentityID from the authenticated job
	// payload, never from the same source as Identity.
	PurposeMeetingJoin Purpose = "meeting_join"
	// PurposeBotSignIn is the human-only sign-in session. It requires a live
	// SignInSession built by newSignInSession, which only this package can call.
	PurposeBotSignIn Purpose = "bot_sign_in"
	// PurposeBotProbe is reserved for the fixed signed-in probe
	// (aceteam-ai/citadel-cli#1763). Authorize refuses it until the probe
	// carries evidence that binds it to the identity it opens.
	PurposeBotProbe Purpose = "bot_probe"
)

// Actor is who is asking to act on a bot_sign_in session. Agents and the node's
// own machinery never drive a signed-in bot account, so only ActorHuman is
// accepted by SignInSession.CheckAction.
type Actor string

const (
	ActorHuman Actor = "human"
	ActorAgent Actor = "agent"
)

const (
	// DefaultSignInLifetime is used when OpenRequest.SignInLifetime is zero.
	DefaultSignInLifetime = 10 * time.Minute
	// MaxSignInLifetime caps every bot_sign_in session. A human signs the bot
	// account in by hand and the session is sealed and probed on Done, so it is
	// deliberately short-lived. A longer request is refused at construction.
	MaxSignInLifetime = 30 * time.Minute
)

var (
	// ErrBotProfileRestricted is returned when a caller is not entitled to open
	// the identity's profile: a generic co-browse start, a MEETING_JOIN that
	// names another identity (or none), an expired or absent bot_sign_in session,
	// an agent action on one, or an unknown purpose. It names no path or key.
	ErrBotProfileRestricted = errors.New("botprofile: bot_profile_restricted: bot profiles open only for a MEETING_JOIN naming the identity, a live human bot_sign_in session, or bot_probe")
	// ErrSignInLifetime is returned when a requested bot_sign_in lifetime is
	// negative or above MaxSignInLifetime.
	ErrSignInLifetime = errors.New("botprofile: bot_sign_in lifetime is above the cap")
)

// OpenRequest is everything the gate and the opener act on. The evidence lives
// in the request so Authorize can check it; the opener reads no other input.
type OpenRequest struct {
	// NodeConfigDir is the node config dir that holds the store.
	NodeConfigDir string
	Identity      Identity
	Shares        ShareProvider
	// ChromiumMajor is the runtime that will run the profile.
	ChromiumMajor int
	Purpose       Purpose
	// JobIdentityID is the identity id named by the MEETING_JOIN payload. For
	// PurposeMeetingJoin it must equal Identity.IdentityID; the platform takes it
	// from the job, so a caller that invents a purpose cannot just clear a bool.
	// The production caller must fill it from the authenticated job payload: a
	// caller that copies Identity.IdentityID into it defeats this check.
	JobIdentityID string
	// SignInLifetime is the requested bot_sign_in lifetime. Zero means
	// DefaultSignInLifetime; anything above MaxSignInLifetime is refused.
	SignInLifetime time.Duration
	// SignIn is the live session for PurposeBotSignIn. OpenFor refuses a request
	// without one; fields on the request alone never open a signed-in profile.
	SignIn *SignInSession
}

// effectiveSignInLifetime applies the default and the cap.
func (r OpenRequest) effectiveSignInLifetime() (time.Duration, error) {
	d := r.SignInLifetime
	if d == 0 {
		d = DefaultSignInLifetime
	}
	if d < 0 || d > MaxSignInLifetime {
		return 0, ErrSignInLifetime
	}
	return d, nil
}

// Authorize decides whether req may touch the identity's profile. It is the
// single gate OpenFor consults and returns ErrBotProfileRestricted for every
// purpose it cannot prove.
func Authorize(req OpenRequest) error {
	if err := req.Identity.validate(); err != nil {
		return err
	}
	switch req.Purpose {
	case PurposeMeetingJoin:
		// The job must name the identity it opens. An empty id would otherwise
		// compare equal to a profile with no identity, but validate() already
		// refuses that, so only an exact match gets through.
		if req.JobIdentityID == "" || req.JobIdentityID != req.Identity.IdentityID {
			return ErrBotProfileRestricted
		}
		return nil
	case PurposeBotSignIn:
		s := req.SignIn
		if s == nil || s.identity != req.Identity || s.purpose != PurposeBotSignIn {
			return ErrBotProfileRestricted
		}
		return s.CheckAction(ActorHuman)
	case PurposeBotProbe:
		// A bare purpose is an assertion, not evidence. Refuse until the probe
		// supplies proof bound to the identity it opens.
		return ErrBotProfileRestricted
	default:
		return ErrBotProfileRestricted
	}
}

// SignInSession is the authorization for one bot_sign_in. It is constructed only
// by newSignInSession (its fields are unexported and the constructor is
// unexported), so no code outside this package can mint a live one; the human
// sign-in entry point that will mint it must live in this package. It records
// the capped lifetime it was built with. Actions are human-only: an agent that
// holds the session is still refused.
type SignInSession struct {
	identity Identity
	purpose  Purpose
	clock    func() time.Time
	lifetime time.Duration
	deadline time.Time
}

// newSignInSession builds and authorizes a bot_sign_in session. It is
// unexported so only the human sign-in entry point in this package can call it. req must carry
// PurposeBotSignIn and a valid identity; now is the clock to use (nil means
// time.Now) and is retained so Expired and CheckAction use the same injected
// time as construction. A lifetime above MaxSignInLifetime is refused here,
// before any profile is touched.
func newSignInSession(req OpenRequest, now func() time.Time) (*SignInSession, error) {
	if req.Purpose != PurposeBotSignIn {
		return nil, ErrBotProfileRestricted
	}
	if err := req.Identity.validate(); err != nil {
		return nil, err
	}
	lifetime, err := req.effectiveSignInLifetime()
	if err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	s := &SignInSession{
		identity: req.Identity,
		purpose:  req.Purpose,
		clock:    now,
		lifetime: lifetime,
		deadline: now().Add(lifetime),
	}
	// Authorize the session we just built, not the bare request: a bot_sign_in
	// without a live SignInSession is refused by the same gate OpenFor uses.
	gated := req
	gated.SignIn = s
	if err := Authorize(gated); err != nil {
		return nil, err
	}
	return s, nil
}

// Deadline is the instant the session stops authorizing actions.
func (s *SignInSession) Deadline() time.Time {
	if s == nil {
		return time.Time{}
	}
	return s.deadline
}

// Lifetime is the capped lifetime the session was built with.
func (s *SignInSession) Lifetime() time.Duration {
	if s == nil {
		return 0
	}
	return s.lifetime
}

// Expired reports whether the session is no longer live. A nil session is
// expired, so an absent session never authorizes anything.
func (s *SignInSession) Expired() bool {
	if s == nil {
		return true
	}
	return !s.clock().Before(s.deadline)
}

// CheckAction refuses every actor that is not a human, and refuses a session
// that has expired. It returns ErrBotProfileRestricted for both, so an agent
// that obtains a live session still cannot act on the signed-in account.
func (s *SignInSession) CheckAction(actor Actor) error {
	if s == nil || s.purpose != PurposeBotSignIn {
		return ErrBotProfileRestricted
	}
	if actor != ActorHuman {
		return ErrBotProfileRestricted
	}
	if s.Expired() {
		return ErrBotProfileRestricted
	}
	return nil
}

// profileNamePrefix is the stem Identity.ProfileName adds before the identity id.
const profileNamePrefix = "bot-"

// IsProfileName reports whether name is a bot-profile blob name (bot-<identity>,
// without the .enc suffix). It is used by the generic co-browse surfaces to keep
// the namespace reserved: the separate bot-profiles directory is the real
// barrier, and refusing the name here is defense in depth so a generic surface
// cannot be pointed at a bot identity by name.
func IsProfileName(name string) bool {
	rest, ok := strings.CutPrefix(name, profileNamePrefix)
	return ok && identityIDPattern.MatchString(rest)
}

// RestrictGenericCobrowse refuses a profile chosen by a generic co-browse
// caller with ErrBotProfileRestricted. Generic surfaces (cobrowse_start and the
// cobrowse MCP tools) never open a bot profile: they may not name a bot profile
// name, and they may not point at the bot-profiles store, however the path is
// reached.
//
// The name rule is defense in depth. The store lives in its own directory
// (botprofile.Dir) outside the generic profile stores, and DenyPath is what
// actually keeps generic file/browser access out of it; this check only stops a
// generic surface from being handed a bot identity by name.
func RestrictGenericCobrowse(profile string) error {
	if profile == "" {
		return nil
	}
	if IsProfileName(profile) {
		return ErrBotProfileRestricted
	}
	// A name is not a path; only inspect path-shaped input so an ordinary
	// profile name cannot be mistaken for a store path.
	if filepath.IsAbs(profile) || strings.ContainsRune(profile, filepath.Separator) {
		if DenyPath(profile) != nil {
			return ErrBotProfileRestricted
		}
	}
	return nil
}
