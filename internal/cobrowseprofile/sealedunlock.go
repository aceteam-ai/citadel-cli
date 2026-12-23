package cobrowseprofile

// Sealed unlock channel for saved browser profiles (citadel-cli#2595).
//
// The browser PIN and the platform share S used to reach the node in the
// clear inside the COBROWSE_SESSION start payload. This file lets a human's
// browser and the platform each seal their half to a node-held key instead,
// bound to a single-use challenge, so the platform relays only ciphertext.
//
// Sealing key. A P-256 ECDH key pair, generated on first use and stored 0600
// under <node config dir>/cobrowse-sealed-unlock/. Its public half is signed
// by the node identity key (KeySigner) over
//
//	SealingKeySignContext 0x00 || be32(version) || uncompressed public key (65 bytes)
//
// (nodeidentity.ContextMessage), so a browser that pins the key on first use
// can check later relays against the node identity. The fingerprint is
// "sha256:" + hex(SHA-256(uncompressed public key)). Rotation is explicit only
// (RotateSealingKey); nothing here replaces a key automatically, and a
// damaged key file is an error, never a silent regeneration.
//
// Challenge. 32 random bytes under a random id, single use, 120 seconds,
// memory only (a restart invalidates every outstanding challenge), bound to
// (profile, owner, mode, reserved session id). At most
// MaxChallengesPerOwner are outstanding per owner. Take removes the challenge
// before anything is decrypted, so a crash or panic cannot leave it reusable.
//
// Envelope (ECIES, matching WebCrypto). JSON {"v":1,"epk","nonce","ct"},
// every field standard base64:
//
//	shared = ECDH(ephemeral, sealing key)                 32 bytes (x coordinate)
//	key    = HKDF-SHA256(ikm = shared, salt = challenge bytes,
//	                     info = EnvelopeInfo(role, epk, sealing public key), 32 bytes)
//	ct     = AES-256-GCM(key, nonce (12 random bytes), plaintext,
//	                     aad = EnvelopeAAD(role, node id, challenge)) || 16-byte tag
//
// EnvelopeInfo is envelopeLabel "/" role 0x00 epk(65) recipient(65).
// EnvelopeAAD is a sequence of be32 length-prefixed fields: envelopeLabel,
// role, node id, challenge id, session id, profile, owner, mode, expiry (unix
// seconds, decimal). The role (RoleUnlock or RoleShare) appears in both, so a
// sealed_share can never be opened as a sealed_unlock or the reverse.
// testdata/sealed_unlock_vector.json is the committed vector for the web and
// iOS clients and the platform verifier.
//
// Residual: pin-on-first-use means the first unlock from a new browser
// trusts the key the platform relays.

import (
	"bytes"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/aceteam-ai/citadel-cli/internal/nodevault"
)

const (
	// FeatureSealedUnlockV1 is the capabilities feature for this channel.
	FeatureSealedUnlockV1 = "cobrowse.sealed_unlock.v1"
	// SealingKeySignContext is the node identity signing context for the
	// sealing public key.
	SealingKeySignContext = "citadel-cobrowse-sealing-key/v1"

	// RoleUnlock labels the envelope the human's browser seals (pin and an
	// optional legacy_secret); RoleShare labels the platform's (s).
	RoleUnlock = "sealed_unlock"
	RoleShare  = "sealed_share"

	// ModeUnlock opens an existing profile; ModeEnroll sets the owner's first
	// browser PIN.
	ModeUnlock = "unlock"
	ModeEnroll = "enroll"

	// ChallengeTTL is how long an issued challenge may be used.
	ChallengeTTL = 120 * time.Second
	// MaxChallengesPerOwner bounds outstanding challenges per owner.
	MaxChallengesPerOwner = 4
	// ChallengeLen is the size of the random challenge.
	ChallengeLen = 32

	sealingDirName  = "cobrowse-sealed-unlock"
	sealingKeyFile  = "sealing-key.yaml"
	envelopeLabel   = "citadel-cobrowse-sealed-unlock/v1"
	envelopeVersion = 1
	gcmNonceLen     = 12
	p256PointLen    = 65
	// maxEnvelopeBytes bounds an envelope before any decoding.
	maxEnvelopeBytes = 8192
)

// Errors. None carries key material, a challenge or a plaintext.
var (
	ErrSealingKeyDamaged   = errors.New("cobrowseprofile: sealing key file is damaged")
	ErrChallengeInvalid    = errors.New("cobrowseprofile: unlock challenge is invalid, expired or already used")
	ErrTooManyChallenges   = errors.New("cobrowseprofile: too many outstanding unlock challenges for this owner")
	ErrInvalidUnlockMode   = errors.New("cobrowseprofile: unlock mode must be unlock or enroll")
	ErrInvalidSessionID    = errors.New("cobrowseprofile: invalid reserved session id")
	ErrEnvelopeMalformed   = errors.New("cobrowseprofile: sealed envelope is malformed")
	ErrInvalidEnvelopeRole = errors.New("cobrowseprofile: unknown envelope role")
)

// KeySigner signs bytes under a context with the node identity key
// (nodeidentity.Store.SignWithContext).
type KeySigner interface {
	SignWithContext(context string, payload []byte) ([]byte, error)
}

// SealingKeyInfo is the public description of the sealing key returned by
// the capabilities action.
type SealingKeyInfo struct {
	PublicKey   string `json:"public_key"` // base64 uncompressed P-256 point
	Signature   string `json:"signature"`  // base64 ASN.1 ECDSA by the node identity key
	Version     uint32 `json:"version"`
	Fingerprint string `json:"fingerprint"`
}

// SealingKeyStore holds the node's sealing key pair.
type SealingKeyStore struct {
	dir string
	mu  sync.Mutex
}

type sealingKeyFileV1 struct {
	Version    uint32 `yaml:"version"`
	PrivateKey string `yaml:"private_key"`
}

// OpenSealingKeyStore returns the store under baseDir (the node config dir).
// It does not touch disk.
func OpenSealingKeyStore(baseDir string) *SealingKeyStore {
	return &SealingKeyStore{dir: filepath.Join(baseDir, sealingDirName)}
}

func (s *SealingKeyStore) path() string { return filepath.Join(s.dir, sealingKeyFile) }

// load reads the key; it returns os.ErrNotExist when there is none.
func (s *SealingKeyStore) load() (*ecdh.PrivateKey, uint32, error) {
	fi, err := os.Lstat(s.path())
	if err != nil {
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 4096 {
		return nil, 0, ErrSealingKeyDamaged
	}
	data, err := os.ReadFile(s.path())
	if err != nil {
		return nil, 0, err
	}
	var f sealingKeyFileV1
	if err := yaml.Unmarshal(data, &f); err != nil || f.Version == 0 {
		return nil, 0, ErrSealingKeyDamaged
	}
	raw, err := unb64(f.PrivateKey)
	if err != nil {
		return nil, 0, ErrSealingKeyDamaged
	}
	defer zero(raw)
	priv, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		return nil, 0, ErrSealingKeyDamaged
	}
	return priv, f.Version, nil
}

func encodeSealingKey(priv *ecdh.PrivateKey, version uint32) ([]byte, error) {
	raw := priv.Bytes()
	defer zero(raw)
	return yaml.Marshal(sealingKeyFileV1{Version: version, PrivateKey: b64(raw)})
}

// loadOrCreate returns the sealing key, generating version 1 on first use.
func (s *SealingKeyStore) loadOrCreate() (*ecdh.PrivateKey, uint32, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	priv, v, err := s.load()
	if err == nil {
		return priv, v, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, 0, err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, 0, fmt.Errorf("cobrowseprofile: create sealing key dir: %w", err)
	}
	priv, err = ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, 0, err
	}
	data, err := encodeSealingKey(priv, 1)
	if err != nil {
		return nil, 0, err
	}
	defer zero(data)
	if err := nodevault.WriteFileExclusive(s.path(), data, 0o600); err != nil {
		if errors.Is(err, os.ErrExist) {
			return s.load()
		}
		return nil, 0, fmt.Errorf("cobrowseprofile: write sealing key: %w", err)
	}
	return priv, 1, nil
}

// Rotate replaces the sealing key with a fresh one at the next version. It is
// only ever called by an explicit operator command. Envelopes sealed to the
// old key no longer open.
func (s *SealingKeyStore) Rotate() (uint32, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, v, err := s.load()
	switch {
	case errors.Is(err, os.ErrNotExist):
		v = 0
	case err != nil:
		return 0, err
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return 0, fmt.Errorf("cobrowseprofile: create sealing key dir: %w", err)
	}
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return 0, err
	}
	data, err := encodeSealingKey(priv, v+1)
	if err != nil {
		return 0, err
	}
	defer zero(data)
	if err := writeFileAtomic(s.path(), data, 0o600); err != nil {
		return 0, fmt.Errorf("cobrowseprofile: write sealing key: %w", err)
	}
	return v + 1, nil
}

// SealingKeyMessage is the payload signed under SealingKeySignContext.
func SealingKeyMessage(version uint32, pub []byte) []byte {
	msg := make([]byte, 4, 4+len(pub))
	binary.BigEndian.PutUint32(msg, version)
	return append(msg, pub...)
}

// SealingKeyFingerprint is "sha256:" + hex of the uncompressed public key.
func SealingKeyFingerprint(pub []byte) string {
	sum := sha256.Sum256(pub)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Info returns the public sealing key, signed by signer, creating the key on
// first use.
func (s *SealingKeyStore) Info(signer KeySigner) (SealingKeyInfo, error) {
	if signer == nil {
		return SealingKeyInfo{}, errors.New("cobrowseprofile: no node identity signer")
	}
	priv, v, err := s.loadOrCreate()
	if err != nil {
		return SealingKeyInfo{}, err
	}
	pub := priv.PublicKey().Bytes()
	sig, err := signer.SignWithContext(SealingKeySignContext, SealingKeyMessage(v, pub))
	if err != nil {
		return SealingKeyInfo{}, fmt.Errorf("cobrowseprofile: sign sealing key: %w", err)
	}
	return SealingKeyInfo{PublicKey: b64(pub), Signature: b64(sig), Version: v, Fingerprint: SealingKeyFingerprint(pub)}, nil
}

// Fingerprint returns the current key's fingerprint, or "" when no key
// exists yet. It never creates one.
func (s *SealingKeyStore) Fingerprint() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	priv, _, err := s.load()
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return SealingKeyFingerprint(priv.PublicKey().Bytes()), nil
}

// ChallengeBinding is what a challenge is bound to.
type ChallengeBinding struct {
	Profile   string
	Owner     string
	Mode      string
	SessionID string
}

// Challenge is one issued unlock challenge.
type Challenge struct {
	ID      string
	Nonce   []byte
	Expires time.Time // whole seconds
	ChallengeBinding
}

// ChallengeTable is the in-memory, single-use challenge table.
type ChallengeTable struct {
	mu  sync.Mutex
	m   map[string]Challenge
	now func() time.Time
}

// NewChallengeTable returns an empty table.
func NewChallengeTable() *ChallengeTable {
	return &ChallengeTable{m: map[string]Challenge{}, now: time.Now}
}

func validateBinding(b ChallengeBinding) error {
	if err := validateNames(b.Owner, b.Profile); err != nil {
		return err
	}
	if b.Mode != ModeUnlock && b.Mode != ModeEnroll {
		return ErrInvalidUnlockMode
	}
	if b.SessionID == "" || len(b.SessionID) > 64 {
		return ErrInvalidSessionID
	}
	return nil
}

// Issue creates a challenge bound to b.
func (t *ChallengeTable) Issue(b ChallengeBinding) (Challenge, error) {
	if err := validateBinding(b); err != nil {
		return Challenge{}, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	n := 0
	for id, c := range t.m {
		if !now.Before(c.Expires) {
			delete(t.m, id)
			continue
		}
		if c.Owner == b.Owner {
			n++
		}
	}
	if n >= MaxChallengesPerOwner {
		return Challenge{}, ErrTooManyChallenges
	}
	idRaw, err := randomBytes(16)
	if err != nil {
		return Challenge{}, err
	}
	nonce, err := randomBytes(ChallengeLen)
	if err != nil {
		return Challenge{}, err
	}
	c := Challenge{
		ID:               "uc-" + hex.EncodeToString(idRaw),
		Nonce:            nonce,
		Expires:          now.Add(ChallengeTTL).Truncate(time.Second),
		ChallengeBinding: b,
	}
	t.m[c.ID] = c
	out := c
	out.Nonce = append([]byte(nil), nonce...)
	return out, nil
}

// Take removes the challenge id and returns it when it was still unexpired.
// The removal happens first, so whatever the caller does next the challenge
// cannot be presented again.
func (t *ChallengeTable) Take(id string) (Challenge, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.m[id]
	delete(t.m, id)
	if !ok || !t.now().Before(c.Expires) {
		return Challenge{}, ErrChallengeInvalid
	}
	return c, nil
}

// Envelope is the wire form of a sealed half.
type Envelope struct {
	V     int    `json:"v"`
	EPK   string `json:"epk"`
	Nonce string `json:"nonce"`
	CT    string `json:"ct"`
}

func validRole(role string) bool { return role == RoleUnlock || role == RoleShare }

func lp32(dst []byte, s string) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(s)))
	return append(dst, s...)
}

// EnvelopeAAD is the AES-GCM associated data for role under challenge c.
func EnvelopeAAD(role, nodeID string, c Challenge) []byte {
	var out []byte
	for _, f := range []string{envelopeLabel, role, nodeID, c.ID, c.SessionID, c.Profile, c.Owner, c.Mode, strconv.FormatInt(c.Expires.Unix(), 10)} {
		out = lp32(out, f)
	}
	return out
}

// EnvelopeInfo is the HKDF info for role.
func EnvelopeInfo(role string, epk, recipient []byte) []byte {
	out := append([]byte(envelopeLabel+"/"+role), 0)
	out = append(out, epk...)
	return append(out, recipient...)
}

func envelopeKey(shared, salt []byte, role string, epk, recipient []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, shared, salt, string(EnvelopeInfo(role, epk, recipient)), 32)
}

// SealEnvelope seals plaintext to the sealing public key for role under
// challenge c. It is the reference sealer the clients must match; the node
// itself only opens envelopes.
func SealEnvelope(recipient *ecdh.PublicKey, role, nodeID string, c Challenge, plaintext []byte) (string, error) {
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	nonce, err := randomBytes(gcmNonceLen)
	if err != nil {
		return "", err
	}
	return sealEnvelopeWith(eph, nonce, recipient, role, nodeID, c, plaintext)
}

func sealEnvelopeWith(eph *ecdh.PrivateKey, nonce []byte, recipient *ecdh.PublicKey, role, nodeID string, c Challenge, plaintext []byte) (string, error) {
	if !validRole(role) {
		return "", ErrInvalidEnvelopeRole
	}
	shared, err := eph.ECDH(recipient)
	if err != nil {
		return "", err
	}
	defer zero(shared)
	epk := eph.PublicKey().Bytes()
	key, err := envelopeKey(shared, c.Nonce, role, epk, recipient.Bytes())
	if err != nil {
		return "", err
	}
	defer zero(key)
	aead, err := gcmFor(key)
	if err != nil {
		return "", err
	}
	ct := aead.Seal(nil, nonce, plaintext, EnvelopeAAD(role, nodeID, c))
	out, err := json.Marshal(Envelope{V: envelopeVersion, EPK: b64(epk), Nonce: b64(nonce), CT: b64(ct)})
	return string(out), err
}

// OpenEnvelope opens one envelope for role under challenge c with the
// node's sealing key. Every failure is ErrChallengeInvalid or
// ErrEnvelopeMalformed and says nothing about which check failed.
func (s *SealingKeyStore) OpenEnvelope(role, nodeID string, c Challenge, raw string) ([]byte, error) {
	if !validRole(role) {
		return nil, ErrInvalidEnvelopeRole
	}
	if len(raw) == 0 || len(raw) > maxEnvelopeBytes {
		return nil, ErrEnvelopeMalformed
	}
	var env Envelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil || env.V != envelopeVersion {
		return nil, ErrEnvelopeMalformed
	}
	epk, err1 := unb64(env.EPK)
	nonce, err2 := unb64(env.Nonce)
	ct, err3 := unb64(env.CT)
	if err1 != nil || err2 != nil || err3 != nil || len(epk) != p256PointLen || len(nonce) != gcmNonceLen {
		return nil, ErrEnvelopeMalformed
	}
	ephPub, err := ecdh.P256().NewPublicKey(epk)
	if err != nil {
		return nil, ErrEnvelopeMalformed
	}
	s.mu.Lock()
	priv, _, err := s.load()
	s.mu.Unlock()
	if err != nil {
		return nil, ErrChallengeInvalid
	}
	shared, err := priv.ECDH(ephPub)
	if err != nil {
		return nil, ErrEnvelopeMalformed
	}
	defer zero(shared)
	key, err := envelopeKey(shared, c.Nonce, role, epk, priv.PublicKey().Bytes())
	if err != nil {
		return nil, ErrChallengeInvalid
	}
	defer zero(key)
	aead, err := gcmFor(key)
	if err != nil {
		return nil, ErrChallengeInvalid
	}
	plain, err := aead.Open(nil, nonce, ct, EnvelopeAAD(role, nodeID, c))
	if err != nil {
		return nil, ErrChallengeInvalid
	}
	return plain, nil
}

// UnlockSecrets is the decrypted sealed_unlock plaintext.
type UnlockSecrets struct {
	PIN          string `json:"pin"`
	LegacySecret string `json:"legacy_secret,omitempty"`
}

// ShareSecret is the decrypted sealed_share plaintext.
type ShareSecret struct {
	S []byte `json:"s"` // base64 on the wire
}

// SealedInputs are both opened halves. Zero drops the share bytes; the PIN
// and legacy secret are Go strings the S7a functions take, so they cannot be
// overwritten in place and are dropped by reference instead.
type SealedInputs struct {
	Unlock UnlockSecrets
	Share  []byte
}

// Zero clears what can be cleared.
func (in *SealedInputs) Zero() {
	zero(in.Share)
	in.Share = nil
	in.Unlock = UnlockSecrets{}
}

// OpenSealed opens both envelopes under c. Either failing is
// ErrChallengeInvalid; the plaintexts are decoded strictly.
func (s *SealingKeyStore) OpenSealed(nodeID string, c Challenge, unlockEnv, shareEnv string) (SealedInputs, error) {
	up, err := s.OpenEnvelope(RoleUnlock, nodeID, c, unlockEnv)
	if err != nil {
		return SealedInputs{}, ErrChallengeInvalid
	}
	defer zero(up)
	sp, err := s.OpenEnvelope(RoleShare, nodeID, c, shareEnv)
	if err != nil {
		return SealedInputs{}, ErrChallengeInvalid
	}
	defer zero(sp)
	var in SealedInputs
	if err := decodeStrict(up, &in.Unlock); err != nil || in.Unlock.PIN == "" {
		return SealedInputs{}, ErrChallengeInvalid
	}
	var share ShareSecret
	if err := decodeStrict(sp, &share); err != nil {
		in.Zero()
		return SealedInputs{}, ErrChallengeInvalid
	}
	if len(share.S) != ShareLen {
		zero(share.S)
		in.Zero()
		return SealedInputs{}, ErrChallengeInvalid
	}
	in.Share = share.S
	return in, nil
}

func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return ErrEnvelopeMalformed
	}
	return nil
}

// Sealed start result codes. Each is secret-free.
const (
	CodeWrongPIN         = "wrong_pin"
	CodeLockedOut        = "locked_out"
	CodeNotEnrolled      = "not_enrolled"
	CodeAlreadyEnrolled  = "already_enrolled"
	CodeChallengeInvalid = "challenge_invalid"
	CodeProfileBusy      = "profile_busy"
	CodeProfileDamaged   = "profile_damaged"
	CodeProfileMissing   = "profile_missing"
	// CodePINPolicy refuses an enrollment PIN shorter than MinBrowserPINLen.
	CodePINPolicy = "pin_policy"
	// CodeUnavailable is any other failure (I/O, a store that cannot be
	// read). Its detail stays in the wrapped error, never in Error().
	CodeUnavailable = "unavailable"
)

// SealedUnlockError is a refused sealed start. Error() renders only the code
// and the counters, never a secret.
type SealedUnlockError struct {
	Code string
	// AttemptsLeft is set for wrong_pin when the owner's lockout state is
	// readable.
	AttemptsLeft *int
	// RetryAfter is set for locked_out.
	RetryAfter time.Time
	err        error
}

func (e *SealedUnlockError) Error() string {
	msg := "sealed profile unlock refused: " + e.Code
	if e.AttemptsLeft != nil {
		msg += " (attempts_left=" + strconv.Itoa(*e.AttemptsLeft) + ")"
	}
	if !e.RetryAfter.IsZero() {
		msg += " (retry_after=" + e.RetryAfter.UTC().Format(time.RFC3339) + ")"
	}
	return msg
}

func (e *SealedUnlockError) Unwrap() error { return e.err }

// SealedStartRequest is the sealed part of a start payload.
type SealedStartRequest struct {
	ChallengeID    string
	Profile        string
	Owner          string
	Mode           string
	SessionID      string // optional; must equal the reserved id when present
	UnlockEnvelope string
	ShareEnvelope  string
}

// SealedUnlocker opens a saved profile from a sealed start.
type SealedUnlocker struct {
	Keys       *SealingKeyStore
	Challenges *ChallengeTable
	PINs       *BrowserPINStore
	NodeID     string
}

// Open checks and consumes the challenge, opens both envelopes, runs the
// browser PIN functions for the challenge's mode and returns the profile
// handle with the reserved session id. Every refusal is a *SealedUnlockError.
// A challenge or envelope failure never reaches the PIN lockout.
func (u *SealedUnlocker) Open(req SealedStartRequest) (*Handle, string, error) {
	c, err := u.Challenges.Take(req.ChallengeID)
	if err != nil {
		return nil, "", &SealedUnlockError{Code: CodeChallengeInvalid, err: err}
	}
	if u.NodeID == "" || c.Profile != req.Profile || c.Owner != req.Owner || c.Mode != req.Mode ||
		(req.SessionID != "" && req.SessionID != c.SessionID) {
		return nil, "", &SealedUnlockError{Code: CodeChallengeInvalid, err: ErrChallengeInvalid}
	}
	in, err := u.Keys.OpenSealed(u.NodeID, c, req.UnlockEnvelope, req.ShareEnvelope)
	if err != nil {
		return nil, "", &SealedUnlockError{Code: CodeChallengeInvalid, err: err}
	}
	defer in.Zero()
	h, err := u.run(c, &in)
	if err != nil {
		return nil, "", u.classify(c.Owner, err)
	}
	return h, c.SessionID, nil
}

func (u *SealedUnlocker) run(c Challenge, in *SealedInputs) (*Handle, error) {
	pin, s, legacy := in.Unlock.PIN, in.Share, in.Unlock.LegacySecret
	switch c.Mode {
	case ModeEnroll:
		if u.PINs.Enrolled(c.Owner) {
			return nil, ErrBrowserPINEnrolled
		}
		if err := u.PINs.Enroll(c.Owner, pin, s); err != nil {
			return nil, err
		}
		if legacy != "" {
			if err := u.PINs.MigrateFromMaster(c.Owner, c.Profile, legacy, pin, s); err != nil {
				return nil, err
			}
		} else if err := u.PINs.CreateProfileKey(c.Owner, c.Profile, pin, s); err != nil {
			return nil, err
		}
		return u.PINs.OpenProfile(c.Owner, c.Profile, pin, s)
	case ModeUnlock:
		if !u.PINs.Enrolled(c.Owner) {
			return nil, ErrBrowserPINNotEnrolled
		}
		if legacy != "" {
			if err := u.PINs.MigrateFromMaster(c.Owner, c.Profile, legacy, pin, s); err != nil {
				return nil, err
			}
			return u.PINs.OpenProfile(c.Owner, c.Profile, pin, s)
		}
		h, err := u.PINs.OpenProfile(c.Owner, c.Profile, pin, s)
		if errors.Is(err, ErrNoProfileKey) {
			// An enrolled owner's new profile name: give it a key, then open.
			if err := u.PINs.CreateProfileKey(c.Owner, c.Profile, pin, s); err != nil {
				return nil, err
			}
			return u.PINs.OpenProfile(c.Owner, c.Profile, pin, s)
		}
		return h, err
	}
	return nil, ErrInvalidUnlockMode
}

func (u *SealedUnlocker) classify(owner string, err error) *SealedUnlockError {
	e := &SealedUnlockError{err: err}
	var lo *nodevault.ErrLockedOut
	switch {
	case errors.As(err, &lo):
		e.Code, e.RetryAfter = CodeLockedOut, lo.Until
	case errors.Is(err, ErrBrowserPINWrong), errors.Is(err, nodevault.ErrWrongPIN):
		e.Code = CodeWrongPIN
		if errors.Is(err, ErrBrowserPINWrong) {
			if l, lerr := u.PINs.Lockout(owner); lerr == nil {
				if st := l.Status(); !st.Unavailable {
					left := st.AttemptsBeforeLockout()
					e.AttemptsLeft = &left
				}
			}
		}
	case errors.Is(err, ErrBrowserPINNotEnrolled):
		e.Code = CodeNotEnrolled
	case errors.Is(err, ErrBrowserPINEnrolled):
		e.Code = CodeAlreadyEnrolled
	case errors.Is(err, ErrProfileBusy):
		e.Code = CodeProfileBusy
	case errors.Is(err, ErrBrowserPINCorrupt), errors.Is(err, ErrSealingKeyDamaged):
		e.Code = CodeProfileDamaged
	case errors.Is(err, ErrNoMasterProfile), errors.Is(err, ErrNoProfileKey):
		e.Code = CodeProfileMissing
	case errors.Is(err, ErrBrowserPINPolicy):
		e.Code = CodePINPolicy
	case errors.Is(err, ErrBrowserPINShare), errors.Is(err, ErrInvalidOwner), errors.Is(err, ErrInvalidName):
		e.Code = CodeChallengeInvalid
	default:
		e.Code = CodeUnavailable
	}
	return e
}
