package cobrowseprofile

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/nodeidentity"
)

var updateSealedVector = flag.Bool("update-sealed-vector", false, "rewrite testdata/sealed_unlock_vector.json")

const (
	suNodeID  = "node-test-1"
	suProfile = "work"
	suSession = "cb-0123456789abcdef"
)

type suFixture struct {
	keys  *SealingKeyStore
	table *ChallengeTable
	pins  *BrowserPINStore
	u     *SealedUnlocker
	pub   *ecdh.PublicKey
}

func newSUFixture(t *testing.T) *suFixture {
	t.Helper()
	dir := t.TempDir()
	f := &suFixture{keys: OpenSealingKeyStore(dir), table: NewChallengeTable(), pins: OpenBrowserPINStore(dir)}
	f.u = &SealedUnlocker{Keys: f.keys, Challenges: f.table, PINs: f.pins, NodeID: suNodeID}
	priv, _, err := f.keys.loadOrCreate()
	if err != nil {
		t.Fatal(err)
	}
	f.pub = priv.PublicKey()
	return f
}

func (f *suFixture) issue(t *testing.T, mode string) Challenge {
	t.Helper()
	c, err := f.table.Issue(ChallengeBinding{Profile: suProfile, Owner: bpOwner, Mode: mode, SessionID: suSession})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func seal(t *testing.T, pub *ecdh.PublicKey, role, nodeID string, c Challenge, v any) string {
	t.Helper()
	pt, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	env, err := SealEnvelope(pub, role, nodeID, c, pt)
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func (f *suFixture) request(t *testing.T, c Challenge, pin string, s []byte) SealedStartRequest {
	t.Helper()
	return SealedStartRequest{
		ChallengeID: c.ID, Profile: c.Profile, Owner: c.Owner, Mode: c.Mode,
		UnlockEnvelope: seal(t, f.pub, RoleUnlock, suNodeID, c, UnlockSecrets{PIN: pin}),
		ShareEnvelope:  seal(t, f.pub, RoleShare, suNodeID, c, ShareSecret{S: s}),
	}
}

func wantCode(t *testing.T, err error, code string) *SealedUnlockError {
	t.Helper()
	var se *SealedUnlockError
	if !errors.As(err, &se) || se.Code != code {
		t.Fatalf("want code %s, got %v", code, err)
	}
	return se
}

func failures(t *testing.T, st *BrowserPINStore) int {
	t.Helper()
	l, err := st.Lockout(bpOwner)
	if err != nil {
		t.Fatal(err)
	}
	return l.Status().FailedAttempts
}

func TestSealedEnrollThenUnlockRoundTrip(t *testing.T) {
	f := newSUFixture(t)
	c := f.issue(t, ModeEnroll)
	h, id, err := f.u.Open(f.request(t, c, bpPIN, share(7)))
	if err != nil {
		t.Fatalf("enroll: %v", err)
	}
	if id != suSession {
		t.Fatalf("session id = %q", id)
	}
	persistCookie(t, h)
	h.Close()

	c = f.issue(t, ModeUnlock)
	h, _, err = f.u.Open(f.request(t, c, bpPIN, share(7)))
	if err != nil {
		t.Fatalf("unlock: %v", err)
	}
	defer h.Close()
	dst, err := materialize(t, h)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "Default/Cookies"))
	if err != nil || string(got) != bpCookie {
		t.Fatalf("cookie after sealed unlock: %q %v", got, err)
	}
}

func TestSealedEnrollWhenAlreadyEnrolled(t *testing.T) {
	f := newSUFixture(t)
	if err := f.pins.Enroll(bpOwner, bpPIN, share(1)); err != nil {
		t.Fatal(err)
	}
	_, _, err := f.u.Open(f.request(t, f.issue(t, ModeEnroll), bpPIN, share(1)))
	wantCode(t, err, CodeAlreadyEnrolled)
}

func TestSealedUnlockNotEnrolled(t *testing.T) {
	f := newSUFixture(t)
	_, _, err := f.u.Open(f.request(t, f.issue(t, ModeUnlock), bpPIN, share(1)))
	wantCode(t, err, CodeNotEnrolled)
}

func TestSealedWrongPINCountsAndConsumesChallenge(t *testing.T) {
	f := newSUFixture(t)
	enrolledProfile(t, f.pins, suProfile)
	c := f.issue(t, ModeUnlock)
	req := f.request(t, c, "999999", share(1))
	_, _, err := f.u.Open(req)
	se := wantCode(t, err, CodeWrongPIN)
	if se.AttemptsLeft == nil || *se.AttemptsLeft != 4 {
		t.Fatalf("attempts left = %v", se.AttemptsLeft)
	}
	if failures(t, f.pins) != 1 {
		t.Fatal("a wrong PIN must count on the browser PIN lockout")
	}
	if strings.Contains(err.Error(), "999999") {
		t.Fatal("error carries the PIN")
	}
	_, _, err = f.u.Open(req)
	wantCode(t, err, CodeChallengeInvalid)
	if failures(t, f.pins) != 1 {
		t.Fatal("a replayed challenge counted as a PIN attempt")
	}
}

func TestSealedChallengeRefusals(t *testing.T) {
	f := newSUFixture(t)
	enrolledProfile(t, f.pins, suProfile)
	now := time.Now()
	f.table.now = func() time.Time { return now }

	cases := map[string]func(t *testing.T) SealedStartRequest{
		"replay": func(t *testing.T) SealedStartRequest {
			c := f.issue(t, ModeUnlock)
			req := f.request(t, c, bpPIN, share(1))
			h, _, err := f.u.Open(req)
			if err != nil {
				t.Fatalf("first use: %v", err)
			}
			h.Close()
			return req
		},
		"expired": func(t *testing.T) SealedStartRequest {
			c := f.issue(t, ModeUnlock)
			req := f.request(t, c, bpPIN, share(1))
			f.table.now = func() time.Time { return now.Add(ChallengeTTL + time.Second) }
			t.Cleanup(func() { f.table.now = func() time.Time { return now } })
			return req
		},
		"unknown id": func(t *testing.T) SealedStartRequest {
			req := f.request(t, f.issue(t, ModeUnlock), bpPIN, share(1))
			req.ChallengeID = "uc-00"
			return req
		},
		"other profile": func(t *testing.T) SealedStartRequest {
			req := f.request(t, f.issue(t, ModeUnlock), bpPIN, share(1))
			req.Profile = "other"
			return req
		},
		"other owner": func(t *testing.T) SealedStartRequest {
			req := f.request(t, f.issue(t, ModeUnlock), bpPIN, share(1))
			req.Owner = "owner-b"
			return req
		},
		"other mode": func(t *testing.T) SealedStartRequest {
			req := f.request(t, f.issue(t, ModeUnlock), bpPIN, share(1))
			req.Mode = ModeEnroll
			return req
		},
		"other session": func(t *testing.T) SealedStartRequest {
			req := f.request(t, f.issue(t, ModeUnlock), bpPIN, share(1))
			req.SessionID = "cb-ffffffffffffffff"
			return req
		},
		"swapped roles": func(t *testing.T) SealedStartRequest {
			req := f.request(t, f.issue(t, ModeUnlock), bpPIN, share(1))
			req.UnlockEnvelope, req.ShareEnvelope = req.ShareEnvelope, req.UnlockEnvelope
			return req
		},
		"wrong role label": func(t *testing.T) SealedStartRequest {
			c := f.issue(t, ModeUnlock)
			req := f.request(t, c, bpPIN, share(1))
			// The unlock plaintext sealed under the share label.
			req.UnlockEnvelope = seal(t, f.pub, RoleShare, suNodeID, c, UnlockSecrets{PIN: bpPIN})
			return req
		},
		"aad sealed for another node": func(t *testing.T) SealedStartRequest {
			c := f.issue(t, ModeUnlock)
			req := f.request(t, c, bpPIN, share(1))
			req.UnlockEnvelope = seal(t, f.pub, RoleUnlock, "node-test-2", c, UnlockSecrets{PIN: bpPIN})
			return req
		},
		"aad with other expiry": func(t *testing.T) SealedStartRequest {
			c := f.issue(t, ModeUnlock)
			req := f.request(t, c, bpPIN, share(1))
			c2 := c
			c2.Expires = c.Expires.Add(time.Second)
			req.ShareEnvelope = seal(t, f.pub, RoleShare, suNodeID, c2, ShareSecret{S: share(1)})
			return req
		},
		"flipped ciphertext byte": func(t *testing.T) SealedStartRequest {
			req := f.request(t, f.issue(t, ModeUnlock), bpPIN, share(1))
			var env Envelope
			_ = json.Unmarshal([]byte(req.UnlockEnvelope), &env)
			ct, _ := unb64(env.CT)
			ct[0] ^= 1
			env.CT = b64(ct)
			b, _ := json.Marshal(env)
			req.UnlockEnvelope = string(b)
			return req
		},
		"short share": func(t *testing.T) SealedStartRequest {
			c := f.issue(t, ModeUnlock)
			req := f.request(t, c, bpPIN, share(1))
			req.ShareEnvelope = seal(t, f.pub, RoleShare, suNodeID, c, ShareSecret{S: []byte{1, 2}})
			return req
		},
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			req := mk(t)
			_, _, err := f.u.Open(req)
			wantCode(t, err, CodeChallengeInvalid)
			if n := failures(t, f.pins); n != 0 {
				t.Fatalf("challenge refusal counted as %d PIN attempt(s)", n)
			}
		})
	}
}

func TestSealedAADFieldsAreAllBound(t *testing.T) {
	c := Challenge{ID: "uc-1", Expires: time.Unix(1000, 0), ChallengeBinding: ChallengeBinding{Profile: "p", Owner: "o", Mode: ModeUnlock, SessionID: "s"}}
	base := EnvelopeAAD(RoleUnlock, "n", c)
	mut := []func(Challenge) (string, Challenge){
		func(c Challenge) (string, Challenge) { c.ID = "uc-2"; return "n", c },
		func(c Challenge) (string, Challenge) { c.Profile = "q"; return "n", c },
		func(c Challenge) (string, Challenge) { c.Owner = "x"; return "n", c },
		func(c Challenge) (string, Challenge) { c.Mode = ModeEnroll; return "n", c },
		func(c Challenge) (string, Challenge) { c.SessionID = "t"; return "n", c },
		func(c Challenge) (string, Challenge) { c.Expires = time.Unix(1001, 0); return "n", c },
		func(c Challenge) (string, Challenge) { return "m", c },
	}
	for i, m := range mut {
		n, c2 := m(c)
		if bytes.Equal(EnvelopeAAD(RoleUnlock, n, c2), base) {
			t.Fatalf("mutation %d left the AAD unchanged", i)
		}
	}
	if bytes.Equal(EnvelopeAAD(RoleShare, "n", c), base) {
		t.Fatal("role is not in the AAD")
	}
}

func TestChallengeTableBounds(t *testing.T) {
	tab := NewChallengeTable()
	b := ChallengeBinding{Profile: suProfile, Owner: bpOwner, Mode: ModeUnlock, SessionID: suSession}
	for i := 0; i < MaxChallengesPerOwner; i++ {
		if _, err := tab.Issue(b); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tab.Issue(b); !errors.Is(err, ErrTooManyChallenges) {
		t.Fatalf("want ErrTooManyChallenges, got %v", err)
	}
	other := b
	other.Owner = "owner-b"
	if _, err := tab.Issue(other); err != nil {
		t.Fatalf("another owner is not limited: %v", err)
	}
	for _, bad := range []ChallengeBinding{
		{Profile: suProfile, Owner: bpOwner, Mode: "steal", SessionID: suSession},
		{Profile: "../x", Owner: bpOwner, Mode: ModeUnlock, SessionID: suSession},
		{Profile: suProfile, Owner: "", Mode: ModeUnlock, SessionID: suSession},
		{Profile: suProfile, Owner: bpOwner, Mode: ModeUnlock},
	} {
		if _, err := tab.Issue(bad); err == nil {
			t.Fatalf("issued for %+v", bad)
		}
	}
}

func TestSealingKeyPersistsSignsAndRotatesOnlyExplicitly(t *testing.T) {
	dir := t.TempDir()
	keys := OpenSealingKeyStore(dir)
	if fp, err := keys.Fingerprint(); err != nil || fp != "" {
		t.Fatalf("fingerprint before first use = %q %v", fp, err)
	}
	id := nodeidentity.New(filepath.Join(dir, "identity"))
	info, err := keys.Info(id)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(keys.path())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode: %v %v", fi, err)
	}
	again, err := OpenSealingKeyStore(dir).Info(id)
	if err != nil || again.PublicKey != info.PublicKey || again.Version != 1 {
		t.Fatalf("key not stable: %+v %v", again, err)
	}
	idPub, err := id.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if !verifySealingKey(t, idPub, info) {
		t.Fatal("sealing key signature does not verify")
	}
	tampered := info
	tampered.Version = 2
	if verifySealingKey(t, idPub, tampered) {
		t.Fatal("signature does not bind the version")
	}
	if fp, _ := keys.Fingerprint(); fp != info.Fingerprint {
		t.Fatalf("fingerprint %q != %q", fp, info.Fingerprint)
	}

	v, err := keys.Rotate()
	if err != nil || v != 2 {
		t.Fatalf("rotate: %d %v", v, err)
	}
	rotated, err := keys.Info(id)
	if err != nil || rotated.Version != 2 || rotated.PublicKey == info.PublicKey {
		t.Fatalf("rotated info: %+v %v", rotated, err)
	}

	if err := os.WriteFile(keys.path(), []byte("version: 1\nprivate_key: !!\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := keys.Info(id); !errors.Is(err, ErrSealingKeyDamaged) {
		t.Fatalf("a damaged key must not be regenerated: %v", err)
	}
}

func verifySealingKey(t *testing.T, idPub *ecdsa.PublicKey, info SealingKeyInfo) bool {
	t.Helper()
	pub, err := unb64(info.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := unb64(info.Signature)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := nodeidentity.ContextMessage(SealingKeySignContext, SealingKeyMessage(info.Version, pub))
	if err != nil {
		t.Fatal(err)
	}
	d := sha256.Sum256(msg)
	return ecdsa.VerifyASN1(idPub, d[:], sig)
}

// sealedVector is the committed cross-client test vector. Every byte string
// is hex unless named *_b64. The envelopes are deterministic because the
// ephemeral keys and GCM nonces are fixed here; real clients draw them at
// random.
type sealedVector struct {
	Description           string `json:"description"`
	SealingPrivateKey     string `json:"sealing_private_key"`
	SealingPublicKey      string `json:"sealing_public_key"`
	SealingKeyVersion     uint32 `json:"sealing_key_version"`
	SealingKeyFingerprint string `json:"sealing_key_fingerprint"`
	SealingKeySignContext string `json:"sealing_key_sign_context"`
	SealingKeySignedMsg   string `json:"sealing_key_signed_message"`
	IdentityPublicKeySPKI string `json:"identity_public_key_spki"`
	SealingKeySignature   string `json:"sealing_key_signature"`
	NodeID                string `json:"node_id"`
	ChallengeID           string `json:"challenge_id"`
	Challenge             string `json:"challenge"`
	ExpiresAt             int64  `json:"expires_at"`
	Profile               string `json:"profile"`
	Owner                 string `json:"owner"`
	Mode                  string `json:"mode"`
	SessionID             string `json:"session_id"`
	Roles                 []struct {
		Role             string `json:"role"`
		EphemeralPrivate string `json:"ephemeral_private_key"`
		GCMNonce         string `json:"gcm_nonce"`
		Plaintext        string `json:"plaintext"`
		HKDFInfo         string `json:"hkdf_info"`
		AAD              string `json:"aad"`
		AESKey           string `json:"aes_key"`
		Envelope         string `json:"envelope"`
	} `json:"roles"`
}

func vectorBytes(seed byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = seed + byte(i)
	}
	return out
}

func TestSealedUnlockVector(t *testing.T) {
	path := filepath.Join("testdata", "sealed_unlock_vector.json")
	var v sealedVector
	if *updateSealedVector {
		v = buildSealedVector(t)
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read vector (regenerate with -update-sealed-vector): %v", err)
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	mustHex := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	priv, err := ecdh.P256().NewPrivateKey(mustHex(v.SealingPrivateKey))
	if err != nil {
		t.Fatal(err)
	}
	pub := priv.PublicKey().Bytes()
	if hex.EncodeToString(pub) != v.SealingPublicKey || SealingKeyFingerprint(pub) != v.SealingKeyFingerprint {
		t.Fatal("vector sealing key or fingerprint mismatch")
	}
	msg, _ := nodeidentity.ContextMessage(SealingKeySignContext, SealingKeyMessage(v.SealingKeyVersion, pub))
	if hex.EncodeToString(msg) != v.SealingKeySignedMsg || v.SealingKeySignContext != SealingKeySignContext {
		t.Fatal("vector signed message mismatch")
	}
	idAny, err := x509.ParsePKIXPublicKey(mustHex(v.IdentityPublicKeySPKI))
	if err != nil {
		t.Fatal(err)
	}
	d := sha256.Sum256(msg)
	if !ecdsa.VerifyASN1(idAny.(*ecdsa.PublicKey), d[:], mustHex(v.SealingKeySignature)) {
		t.Fatal("vector signature does not verify")
	}

	c := Challenge{ID: v.ChallengeID, Nonce: mustHex(v.Challenge), Expires: time.Unix(v.ExpiresAt, 0),
		ChallengeBinding: ChallengeBinding{Profile: v.Profile, Owner: v.Owner, Mode: v.Mode, SessionID: v.SessionID}}
	dir := t.TempDir()
	keys := OpenSealingKeyStore(dir)
	if err := os.MkdirAll(keys.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	kd, _ := encodeSealingKey(priv, v.SealingKeyVersion)
	if err := os.WriteFile(keys.path(), kd, 0o600); err != nil {
		t.Fatal(err)
	}
	envs := map[string]string{}
	for _, r := range v.Roles {
		eph, err := ecdh.P256().NewPrivateKey(mustHex(r.EphemeralPrivate))
		if err != nil {
			t.Fatal(err)
		}
		epk := eph.PublicKey().Bytes()
		if hex.EncodeToString(EnvelopeInfo(r.Role, epk, pub)) != r.HKDFInfo {
			t.Fatalf("%s: hkdf info mismatch", r.Role)
		}
		if hex.EncodeToString(EnvelopeAAD(r.Role, v.NodeID, c)) != r.AAD {
			t.Fatalf("%s: aad mismatch", r.Role)
		}
		shared, _ := eph.ECDH(priv.PublicKey())
		key, _ := envelopeKey(shared, c.Nonce, r.Role, epk, pub)
		if hex.EncodeToString(key) != r.AESKey {
			t.Fatalf("%s: aes key mismatch", r.Role)
		}
		env, err := sealEnvelopeWith(eph, mustHex(r.GCMNonce), priv.PublicKey(), r.Role, v.NodeID, c, []byte(r.Plaintext))
		if err != nil || env != r.Envelope {
			t.Fatalf("%s: envelope mismatch: %v", r.Role, err)
		}
		got, err := keys.OpenEnvelope(r.Role, v.NodeID, c, r.Envelope)
		if err != nil || string(got) != r.Plaintext {
			t.Fatalf("%s: open: %q %v", r.Role, got, err)
		}
		envs[r.Role] = r.Envelope
	}
	in, err := keys.OpenSealed(v.NodeID, c, envs[RoleUnlock], envs[RoleShare])
	if err != nil || in.Unlock.PIN == "" || len(in.Share) != ShareLen {
		t.Fatalf("open sealed vector: %v", err)
	}
}

func buildSealedVector(t *testing.T) sealedVector {
	t.Helper()
	priv, err := ecdh.P256().NewPrivateKey(vectorBytes(0x11, 32))
	if err != nil {
		t.Fatal(err)
	}
	pub := priv.PublicKey().Bytes()
	idStore := nodeidentity.New(t.TempDir())
	sig, err := idStore.SignWithContext(SealingKeySignContext, SealingKeyMessage(1, pub))
	if err != nil {
		t.Fatal(err)
	}
	idPub, err := idStore.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	spki, _ := x509.MarshalPKIXPublicKey(idPub)
	msg, _ := nodeidentity.ContextMessage(SealingKeySignContext, SealingKeyMessage(1, pub))
	v := sealedVector{
		Description: "citadel-cli#2595 sealed unlock vector. Hex unless stated; envelopes are the JSON wire form " +
			"with standard base64 fields. epk is the uncompressed P-256 point; ct is AES-GCM ciphertext || 16-byte tag.",
		SealingPrivateKey: hex.EncodeToString(vectorBytes(0x11, 32)), SealingPublicKey: hex.EncodeToString(pub),
		SealingKeyVersion: 1, SealingKeyFingerprint: SealingKeyFingerprint(pub),
		SealingKeySignContext: SealingKeySignContext, SealingKeySignedMsg: hex.EncodeToString(msg),
		IdentityPublicKeySPKI: hex.EncodeToString(spki), SealingKeySignature: hex.EncodeToString(sig),
		NodeID: "node-vector-1", ChallengeID: "uc-000102030405060708090a0b0c0d0e0f",
		Challenge: hex.EncodeToString(vectorBytes(0x40, 32)), ExpiresAt: 1800000000,
		Profile: "work", Owner: "owner-vector", Mode: ModeUnlock, SessionID: "cb-0011223344556677",
	}
	c := Challenge{ID: v.ChallengeID, Nonce: vectorBytes(0x40, 32), Expires: time.Unix(v.ExpiresAt, 0),
		ChallengeBinding: ChallengeBinding{Profile: v.Profile, Owner: v.Owner, Mode: v.Mode, SessionID: v.SessionID}}
	shareB64 := b64(vectorBytes(0x80, 32))
	for i, r := range []struct{ role, plain string }{
		{RoleUnlock, `{"pin":"482916"}`},
		{RoleShare, `{"s":"` + shareB64 + `"}`},
	} {
		ephRaw := vectorBytes(byte(0x21+i*0x20), 32)
		nonce := vectorBytes(byte(0x60+i*0x10), gcmNonceLen)
		eph, err := ecdh.P256().NewPrivateKey(ephRaw)
		if err != nil {
			t.Fatal(err)
		}
		epk := eph.PublicKey().Bytes()
		shared, _ := eph.ECDH(priv.PublicKey())
		key, _ := envelopeKey(shared, c.Nonce, r.role, epk, pub)
		env, err := sealEnvelopeWith(eph, nonce, priv.PublicKey(), r.role, v.NodeID, c, []byte(r.plain))
		if err != nil {
			t.Fatal(err)
		}
		v.Roles = append(v.Roles, struct {
			Role             string `json:"role"`
			EphemeralPrivate string `json:"ephemeral_private_key"`
			GCMNonce         string `json:"gcm_nonce"`
			Plaintext        string `json:"plaintext"`
			HKDFInfo         string `json:"hkdf_info"`
			AAD              string `json:"aad"`
			AESKey           string `json:"aes_key"`
			Envelope         string `json:"envelope"`
		}{r.role, hex.EncodeToString(ephRaw), hex.EncodeToString(nonce), r.plain,
			hex.EncodeToString(EnvelopeInfo(r.role, epk, pub)), hex.EncodeToString(EnvelopeAAD(r.role, v.NodeID, c)),
			hex.EncodeToString(key), env})
	}
	return v
}
