package jobs

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/cobrowseprofile"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

const (
	sealedTestNode  = "node-test-1"
	sealedTestOwner = "owner-a"
	sealedTestPIN   = "482916"
)

type sealedHarness struct {
	h        *CobrowseSessionHandler
	identity *nodeidentity.Store
	launched []string
}

func newSealedHarness(t *testing.T) *sealedHarness {
	t.Helper()
	dir := t.TempDir()
	id := nodeidentity.New(filepath.Join(dir, "identity"))
	h := NewCobrowseSessionHandlerWithManager(platform.NewCobrowseSessionManager(t.TempDir(), 2))
	h.sealed = &sealedDeps{
		unlocker: &cobrowseprofile.SealedUnlocker{
			Keys:       cobrowseprofile.OpenSealingKeyStore(dir),
			Challenges: cobrowseprofile.NewChallengeTable(),
			PINs:       cobrowseprofile.OpenBrowserPINStore(dir),
			NodeID:     sealedTestNode,
		},
		signer: id,
	}
	sh := &sealedHarness{h: h, identity: id}
	prev := sealedLaunch
	sealedLaunch = func(_ *platform.CobrowseSessionManager, id, _ string, profile platform.SessionProfile) (platform.CobrowseSessionStatus, error) {
		sh.launched = append(sh.launched, id)
		if profile == nil {
			t.Fatal("sealed start launched without a profile")
		}
		_ = profile.Close()
		return platform.CobrowseSessionStatus{ID: id}, nil
	}
	t.Cleanup(func() { sealedLaunch = prev })
	return sh
}

func (s *sealedHarness) run(t *testing.T, payload map[string]string) ([]byte, error) {
	t.Helper()
	return s.h.Execute(JobContext{}, &nexus.Job{ID: "test", Type: "COBROWSE_SESSION", Payload: payload})
}

type capsResult struct {
	Features   []string                       `json:"features"`
	SealingKey cobrowseprofile.SealingKeyInfo `json:"sealing_key"`
}

func (s *sealedHarness) caps(t *testing.T) capsResult {
	t.Helper()
	out, err := s.run(t, map[string]string{"action": "capabilities"})
	if err != nil {
		t.Fatal(err)
	}
	var got capsResult
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	return got
}

type challengeResult struct {
	ChallengeID string `json:"challenge_id"`
	Challenge   string `json:"challenge"`
	SessionID   string `json:"session_id"`
	ExpiresAt   int64  `json:"expires_at"`
	NodeID      string `json:"node_id"`
	Fingerprint string `json:"sealing_key_fingerprint"`
}

func (s *sealedHarness) challenge(t *testing.T, mode string) (challengeResult, error) {
	t.Helper()
	out, err := s.run(t, map[string]string{"action": "unlock_challenge", "profile": "work", "owner": sealedTestOwner, "mode": mode})
	if err != nil {
		return challengeResult{}, err
	}
	var c challengeResult
	if err := json.Unmarshal(out, &c); err != nil {
		t.Fatal(err)
	}
	return c, nil
}

// startPayload seals both halves exactly as a browser and the platform
// would, from the public values the node handed out.
func (s *sealedHarness) startPayload(t *testing.T, cr challengeResult, mode, pin string) map[string]string {
	t.Helper()
	raw, _ := base64.StdEncoding.DecodeString(s.caps(t).SealingKey.PublicKey)
	pub, err := ecdh.P256().NewPublicKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	nonce, _ := base64.StdEncoding.DecodeString(cr.Challenge)
	c := cobrowseprofile.Challenge{ID: cr.ChallengeID, Nonce: nonce, Expires: time.Unix(cr.ExpiresAt, 0),
		ChallengeBinding: cobrowseprofile.ChallengeBinding{Profile: "work", Owner: sealedTestOwner, Mode: mode, SessionID: cr.SessionID}}
	unlockPT, _ := json.Marshal(cobrowseprofile.UnlockSecrets{PIN: pin})
	sharePT, _ := json.Marshal(cobrowseprofile.ShareSecret{S: []byte(strings.Repeat("s", cobrowseprofile.ShareLen))})
	ue, err := cobrowseprofile.SealEnvelope(pub, cobrowseprofile.RoleUnlock, cr.NodeID, c, unlockPT)
	if err != nil {
		t.Fatal(err)
	}
	se, err := cobrowseprofile.SealEnvelope(pub, cobrowseprofile.RoleShare, cr.NodeID, c, sharePT)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"action": "start", "url": "about:blank", "profile": "work", "owner": sealedTestOwner, "mode": mode,
		"challenge_id": cr.ChallengeID, "session_id": cr.SessionID,
		CobrowseSealedUnlockKey: ue, CobrowseSealedShareKey: se,
	}
}

func wantSealedCode(t *testing.T, err error, code string) {
	t.Helper()
	var se *cobrowseprofile.SealedUnlockError
	if !errors.As(err, &se) || se.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}

func TestCobrowseSession_CapabilitiesAdvertiseSignedSealingKey(t *testing.T) {
	s := newSealedHarness(t)
	got := s.caps(t)
	found := false
	for _, f := range got.Features {
		found = found || f == cobrowseprofile.FeatureSealedUnlockV1
	}
	if !found || got.SealingKey.Version != 1 || !strings.HasPrefix(got.SealingKey.Fingerprint, "sha256:") {
		t.Fatalf("capabilities = %+v", got)
	}
	pub, _ := base64.StdEncoding.DecodeString(got.SealingKey.PublicKey)
	sig, _ := base64.StdEncoding.DecodeString(got.SealingKey.Signature)
	msg, _ := nodeidentity.ContextMessage(cobrowseprofile.SealingKeySignContext, cobrowseprofile.SealingKeyMessage(got.SealingKey.Version, pub))
	idPub, err := s.identity.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	d := sha256.Sum256(msg)
	if !ecdsa.VerifyASN1(idPub, d[:], sig) {
		t.Fatal("sealing key signature does not verify against the node identity key")
	}
}

func TestCobrowseSession_CapabilitiesWithoutNodeIdentityOmitSealedUnlock(t *testing.T) {
	out, err := runSession(t, map[string]string{"action": "capabilities"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), cobrowseprofile.FeatureSealedUnlockV1) || strings.Contains(string(out), "sealing_key") {
		t.Fatalf("sealed unlock advertised without a node identity: %s", out)
	}
	if _, err := runSession(t, map[string]string{"action": "unlock_challenge", "profile": "work", "owner": sealedTestOwner, "mode": "unlock"}); err == nil {
		t.Fatal("unlock_challenge served without a node identity")
	}
}

func TestCobrowseSession_SealedEnrollUnlockAndRefusals(t *testing.T) {
	s := newSealedHarness(t)

	cr, err := s.challenge(t, "enroll")
	if err != nil {
		t.Fatal(err)
	}
	if cr.NodeID != sealedTestNode || cr.Fingerprint != s.caps(t).SealingKey.Fingerprint {
		t.Fatalf("challenge = %+v", cr)
	}
	start := s.startPayload(t, cr, "enroll", sealedTestPIN)
	out, err := s.run(t, start)
	if err != nil {
		t.Fatalf("sealed enroll start: %v", err)
	}
	if len(s.launched) != 1 || s.launched[0] != cr.SessionID || !strings.Contains(string(out), cr.SessionID) {
		t.Fatalf("launched %v under reserved %s: %s", s.launched, cr.SessionID, out)
	}

	// Replay of the used challenge.
	_, err = s.run(t, start)
	wantSealedCode(t, err, cobrowseprofile.CodeChallengeInvalid)

	// Enrollment again for an owner who has a browser PIN.
	_, err = s.challenge(t, "enroll")
	wantSealedCode(t, err, cobrowseprofile.CodeAlreadyEnrolled)

	// Wrong PIN on unlock.
	cr, err = s.challenge(t, "unlock")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.run(t, s.startPayload(t, cr, "unlock", "000000"))
	wantSealedCode(t, err, cobrowseprofile.CodeWrongPIN)
	if strings.Contains(err.Error(), "000000") {
		t.Fatal("error carries the PIN")
	}

	// Correct PIN on a fresh challenge.
	cr, err = s.challenge(t, "unlock")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.run(t, s.startPayload(t, cr, "unlock", sealedTestPIN)); err != nil {
		t.Fatalf("sealed unlock start: %v", err)
	}
	if len(s.launched) != 2 || s.launched[1] != cr.SessionID {
		t.Fatalf("launched %v", s.launched)
	}
}

func TestCobrowseSession_SealedStartRefusesPlainPinAlongside(t *testing.T) {
	s := newSealedHarness(t)
	cr, err := s.challenge(t, "enroll")
	if err != nil {
		t.Fatal(err)
	}
	p := s.startPayload(t, cr, "enroll", sealedTestPIN)
	p["pin"] = sealedTestPIN
	if _, err := s.run(t, p); err == nil || !strings.Contains(err.Error(), "pin") {
		t.Fatalf("want refusal of pin alongside envelopes, got %v", err)
	}
	if len(s.launched) != 0 {
		t.Fatal("launched despite the refusal")
	}
}
