package jobs

// Sealed unlock for saved browser profiles (citadel-cli#2595). The
// unlock_challenge action reserves a session id and issues a single-use
// challenge; a start carrying sealed_unlock and sealed_share opens the
// profile through cobrowseprofile.SealedUnlocker and launches it under that
// reserved id. The envelopes are ciphertext but are still dropped from every
// retained copy (jobprivacy). The audit line records profile, owner, mode and
// outcome code only.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowseprofile"
	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// CobrowseSessionActionUnlockChallenge issues a sealed unlock challenge.
const CobrowseSessionActionUnlockChallenge = "unlock_challenge"

// Sealed start payload fields.
const (
	CobrowseSealedUnlockKey = jobprivacy.SealedUnlockKey
	CobrowseSealedShareKey  = jobprivacy.SealedShareKey
)

// sealedChallenges is the node's one challenge table. It lives in memory
// only, so a restart invalidates every outstanding challenge.
var sealedChallenges = cobrowseprofile.NewChallengeTable()

// sealedLaunch starts the unlocked profile under the reserved id. Tests
// replace it so no real browser is needed.
var sealedLaunch = func(mgr *platform.CobrowseSessionManager, id, url string, profile platform.SessionProfile) (platform.CobrowseSessionStatus, error) {
	return mgr.StartSessionWithID(id, url, profile)
}

// sealedDeps is what the sealed unlock channel needs on this node.
type sealedDeps struct {
	unlocker *cobrowseprofile.SealedUnlocker
	signer   cobrowseprofile.KeySigner
}

// sealedUnlock returns the channel's dependencies, or nil when this handler
// has no node identity (then the feature is neither advertised nor served).
func (h *CobrowseSessionHandler) sealedUnlock() *sealedDeps {
	if h.sealed != nil {
		return h.sealed
	}
	if h.recoveryNodeID == "" || h.recoveryRoot == nil {
		return nil
	}
	dir := h.recoveryRoot()
	if dir == "" {
		return nil
	}
	return &sealedDeps{
		unlocker: &cobrowseprofile.SealedUnlocker{
			Keys:       cobrowseprofile.OpenSealingKeyStore(dir),
			Challenges: sealedChallenges,
			PINs:       cobrowseprofile.OpenBrowserPINStore(dir),
			NodeID:     h.recoveryNodeID,
		},
		signer: nodeidentity.Convergent(dir),
	}
}

func hasSealedFields(job *nexus.Job) bool {
	_, a := job.Payload[CobrowseSealedUnlockKey]
	_, b := job.Payload[CobrowseSealedShareKey]
	return a || b
}

// sealedCapabilities adds the feature and the signed sealing key, creating
// the key on first use. A failure leaves the feature unadvertised.
func (h *CobrowseSessionHandler) sealedCapabilities(ctx JobContext, out map[string]any, features []string) []string {
	d := h.sealedUnlock()
	if d == nil {
		return features
	}
	info, err := d.unlocker.Keys.Info(d.signer)
	if err != nil {
		ctx.Log("warn", "     - sealed profile unlock unavailable: %v", err)
		return features
	}
	out["sealing_key"] = info
	return append(features, cobrowseprofile.FeatureSealedUnlockV1)
}

func sealedAudit(profile, owner, mode, outcome string) {
	log.Printf("[cobrowse] audit sealed_unlock profile=%s owner=%s mode=%s outcome=%s", profile, owner, mode, outcome)
}

func (h *CobrowseSessionHandler) unlockChallenge(job *nexus.Job) ([]byte, error) {
	d := h.sealedUnlock()
	if d == nil {
		return nil, fmt.Errorf("sealed profile unlock is not available on this node")
	}
	p := job.Payload
	profile, owner, mode := p["profile"], p["owner"], p["mode"]
	if err := RestrictGenericCobrowse(profile); err != nil {
		return nil, err
	}
	if mode == cobrowseprofile.ModeEnroll && d.unlocker.PINs.Enrolled(owner) {
		sealedAudit(profile, owner, mode, cobrowseprofile.CodeAlreadyEnrolled)
		return nil, &cobrowseprofile.SealedUnlockError{Code: cobrowseprofile.CodeAlreadyEnrolled}
	}
	info, err := d.unlocker.Keys.Info(d.signer)
	if err != nil {
		return nil, fmt.Errorf("sealed profile unlock is not available on this node: %w", err)
	}
	c, err := d.unlocker.Challenges.Issue(cobrowseprofile.ChallengeBinding{
		Profile: profile, Owner: owner, Mode: mode, SessionID: platform.NewCobrowseSessionID(),
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"challenge_id":            c.ID,
		"challenge":               base64.StdEncoding.EncodeToString(c.Nonce),
		"session_id":              c.SessionID,
		"expires_at":              c.Expires.Unix(),
		"node_id":                 d.unlocker.NodeID,
		"profile":                 c.Profile,
		"owner":                   c.Owner,
		"mode":                    c.Mode,
		"sealing_key_fingerprint": info.Fingerprint,
		"sealing_key_version":     info.Version,
	})
}

// sealedStart opens a saved profile from the two envelopes and launches it
// under the session id the challenge reserved. A plain pin alongside the
// envelopes is refused rather than guessed between.
func (h *CobrowseSessionHandler) sealedStart(mgr *platform.CobrowseSessionManager, job *nexus.Job) ([]byte, error) {
	d := h.sealedUnlock()
	if d == nil {
		return nil, fmt.Errorf("sealed profile unlock is not available on this node")
	}
	p := job.Payload
	if _, ok := p[jobprivacy.PINKey]; ok {
		return nil, fmt.Errorf("a sealed start must not also carry 'pin'")
	}
	if p["effect_guard"] != "" || p["granted_sites"] != "" {
		return nil, fmt.Errorf("effect guard v1 requires a fresh browser profile")
	}
	if p["download"] == "deny" {
		return nil, fmt.Errorf("download deny is not supported for a sealed profile start yet")
	}
	if policy := p["download"]; policy != "" && policy != "allow" {
		return nil, fmt.Errorf("unsupported download policy")
	}
	width, height, hasViewport, err := parseCobrowseViewport(p, false)
	if err != nil {
		return nil, err
	}
	profile, owner, mode := p["profile"], p["owner"], p["mode"]
	if err := RestrictGenericCobrowse(profile); err != nil {
		return nil, err
	}
	handle, id, err := d.unlocker.Open(cobrowseprofile.SealedStartRequest{
		ChallengeID: p["challenge_id"], Profile: profile, Owner: owner, Mode: mode,
		SessionID: p["session_id"], UnlockEnvelope: p[CobrowseSealedUnlockKey], ShareEnvelope: p[CobrowseSealedShareKey],
	})
	if err != nil {
		code := cobrowseprofile.CodeUnavailable
		var se *cobrowseprofile.SealedUnlockError
		if errors.As(err, &se) {
			code = se.Code
		}
		sealedAudit(profile, owner, mode, code)
		return nil, err
	}
	// The manager owns handle from here and closes it on every path.
	st, err := sealedLaunch(mgr, id, p["url"], handle)
	if err == nil && hasViewport {
		if st, err = mgr.SetViewport(st.ID, width, height); err != nil {
			_ = mgr.Stop(id)
		}
	}
	if err != nil {
		sealedAudit(profile, owner, mode, "launch_failed")
		return nil, err
	}
	sealedAudit(profile, owner, mode, "ok")
	return sessionStatusResult(mgr.WithPageSignals(st))
}
