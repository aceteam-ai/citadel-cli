package cobrowseprofile

// Per-person browser PIN for saved node browser profiles (citadel-cli#2594).
//
// A node-mode persistent profile used to be sealed under the node master
// secret, so every wrong profile guess counted against the master lockout and
// the master secret had to be a passphrase (#820). This file adds a separate
// key source: one browser PIN per person (owner id) per node, plus a 32-byte
// share S that the platform releases only after a fresh human unlock and that
// the caller supplies on every call. Design note: docs/cobrowse-browser-pin.md.
//
// Construction (strings pinned by tests):
//
//	stretched = Argon2id(pin || pepper, salt)          nodevault parameters
//	KEK       = HKDF-SHA256(ikm = stretched || S, salt = nil,
//	                        info = "cobrowse-profile-kek/v1", 32 bytes)
//	verifier  = AES-256-GCM(KEK, nonce, random32,
//	                        aad = "cobrowse-browser-pin/verifier/v1" 0x00 lp(owner))
//	wrap(DK)  = AES-256-GCM(KEK, nonce, DK,
//	                        aad = "cobrowse-profile-wrap" 0x00 lp(owner) lp(profile) lp("v1"))
//	blob      = cobrowseprofile Handle sealed by dkSealer: 0x01 || nonce ||
//	            AES-256-GCM(DK, nonce, tar, aad = blobContext(owner, profile))
//
// stretched and S both have fixed lengths, so the concatenation is
// unambiguous. lp(x) is a uvarint length followed by x. Every nonce is 12
// random bytes from crypto/rand. Each profile has its own random DK; the KEK
// only wraps DKs, so changing the PIN rewrites one small file and never
// re-encrypts a blob.
//
// #820 amendment: the at-rest entropy refusal does not apply to this wrap. A
// disk-only attacker has the salt, parameters, pepper and wraps but not S, so
// the KEK input cannot be formed and no PIN guess can be tested offline. An
// attacker holding both S and the disk can guess a 6-digit PIN offline; that
// trade-off is deliberate.
//
// Nothing here writes the PIN, S or the KEK. Wrong PIN and wrong S are
// indistinguishable and both count against this owner's own lockout, which is
// a separate state file from the master vault's.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/aceteam-ai/citadel-cli/internal/nodevault"
)

const (
	// browserPINDirName is the store root under the node config dir. It is a
	// sibling of the master vault, never inside it.
	browserPINDirName = "cobrowse-browser-pin"
	browserPINPepper  = "pepper"
	browserPINKeys    = "keys.yaml"
	browserPINLockout = "lockout.yaml"
	browserPINBlobs   = "profiles"

	kekInfo           = "cobrowse-profile-kek/v1"
	wrapAADLabel      = "cobrowse-profile-wrap"
	wrapVersion       = "v1"
	verifierAADLabel  = "cobrowse-browser-pin/verifier/v1"
	blobContextPrefix = "cobrowse-browser-profile/v1/"
	keysFileVersion   = 1
	dkSealerVersion   = 1

	// ShareLen is the size of the platform-held share S.
	ShareLen = 32
	// MinBrowserPINLen is the shortest accepted browser PIN, in characters.
	MinBrowserPINLen = 6
	// maxBrowserPINBytes bounds the KDF input.
	maxBrowserPINBytes = 1024
	dkLen              = 32
	browserSaltLen     = 16
)

// newBrowserPINParams is the Argon2id cost for a new enrollment. Tests replace
// it; the parameters used are recorded in keys.yaml either way.
var newBrowserPINParams = nodevault.DefaultKDFParams

// Errors. None carries a PIN, S, a key or any derived value.
var (
	ErrBrowserPINPolicy      = errors.New("cobrowseprofile: browser PIN must be at least 6 digits or a passphrase of at least 6 characters")
	ErrBrowserPINShare       = errors.New("cobrowseprofile: platform share has the wrong length")
	ErrBrowserPINWrong       = errors.New("cobrowseprofile: incorrect browser PIN")
	ErrBrowserPINEnrolled    = errors.New("cobrowseprofile: a browser PIN is already enrolled for this owner")
	ErrBrowserPINNotEnrolled = errors.New("cobrowseprofile: no browser PIN is enrolled for this owner")
	ErrBrowserPINCorrupt     = errors.New("cobrowseprofile: browser PIN store is damaged")
	ErrProfileKeyExists      = errors.New("cobrowseprofile: this profile already has a browser PIN key")
	ErrNoProfileKey          = errors.New("cobrowseprofile: this profile has no browser PIN key")
	ErrInvalidOwner          = errors.New("cobrowseprofile: invalid profile owner id")
	ErrNoMasterProfile       = errors.New("cobrowseprofile: no master-sealed profile to migrate")
)

// BrowserPINStore holds every owner's browser PIN material under one node
// config dir.
type BrowserPINStore struct {
	baseDir string
	root    string
}

// OpenBrowserPINStore returns the store under baseDir (the node config dir).
// It does not touch disk.
func OpenBrowserPINStore(baseDir string) *BrowserPINStore {
	return &BrowserPINStore{baseDir: baseDir, root: filepath.Join(baseDir, browserPINDirName)}
}

type sealedBox struct {
	Nonce  string `yaml:"nonce"`
	Sealed string `yaml:"sealed"`
}

type keysFile struct {
	Version  int                  `yaml:"version"`
	KDF      nodevault.KDFParams  `yaml:"kdf"`
	Salt     string               `yaml:"salt"`
	Verifier sealedBox            `yaml:"verifier"`
	Profiles map[string]sealedBox `yaml:"profiles"`
}

func validateOwner(owner string) error {
	if !profileNamePattern.MatchString(owner) {
		return ErrInvalidOwner
	}
	return nil
}

// validateBrowserPIN enforces the browser PIN policy: at least six
// characters, so six digits is the shortest PIN and any longer passphrase is
// accepted. There is no entropy floor here (see the #820 amendment above).
func validateBrowserPIN(pin string) error {
	if !utf8.ValidString(pin) || len(pin) > maxBrowserPINBytes || utf8.RuneCountInString(pin) < MinBrowserPINLen {
		return ErrBrowserPINPolicy
	}
	return nil
}

func validateShare(s []byte) error {
	if len(s) != ShareLen {
		return ErrBrowserPINShare
	}
	return nil
}

func (b *BrowserPINStore) ownerDir(owner string) string { return filepath.Join(b.root, owner) }
func (b *BrowserPINStore) keysPath(owner string) string {
	return filepath.Join(b.ownerDir(owner), browserPINKeys)
}
func (b *BrowserPINStore) blobDir(owner string) string {
	return filepath.Join(b.ownerDir(owner), browserPINBlobs)
}
func (b *BrowserPINStore) pepperPath() string { return filepath.Join(b.root, browserPINPepper) }

// Lockout is this owner's browser PIN limiter. It shares the master vault's
// thresholds and backoff but not its state.
func (b *BrowserPINStore) Lockout(owner string) (*nodevault.Lockout, error) {
	if err := validateOwner(owner); err != nil {
		return nil, err
	}
	return nodevault.OpenLockoutAt(filepath.Join(b.ownerDir(owner), browserPINLockout)), nil
}

// ownerLocks serializes keys.yaml read-modify-write per owner in this process;
// an OS lock next to it does the same across processes.
var ownerLocks sync.Map

func (b *BrowserPINStore) lockOwner(owner string) (func(), error) {
	p := filepath.Join(b.ownerDir(owner), browserPINKeys+lockFileExt)
	mu, _ := ownerLocks.LoadOrStore(absPath(p), &sync.Mutex{})
	m := mu.(*sync.Mutex)
	m.Lock()
	release, err := lockFile(p)
	if err != nil {
		m.Unlock()
		return nil, err
	}
	return func() { release(); m.Unlock() }, nil
}

// Enrolled reports whether owner has a browser PIN on this node.
func (b *BrowserPINStore) Enrolled(owner string) bool {
	if validateOwner(owner) != nil {
		return false
	}
	_, err := os.Stat(b.keysPath(owner))
	return err == nil
}

// Enroll sets owner's first browser PIN on this node. It refuses when one
// already exists (use ChangePIN).
func (b *BrowserPINStore) Enroll(owner, pin string, s []byte) error {
	if err := validateOwner(owner); err != nil {
		return err
	}
	if err := validateBrowserPIN(pin); err != nil {
		return err
	}
	if err := validateShare(s); err != nil {
		return err
	}
	if err := os.MkdirAll(b.ownerDir(owner), 0o700); err != nil {
		return fmt.Errorf("cobrowseprofile: create browser PIN dir: %w", err)
	}
	release, err := b.lockOwner(owner)
	if err != nil {
		return err
	}
	defer release()
	if b.Enrolled(owner) {
		return ErrBrowserPINEnrolled
	}
	pepper, err := nodevault.LoadOrCreatePepperFile(b.pepperPath())
	if err != nil {
		return fmt.Errorf("cobrowseprofile: browser PIN pepper: %w", err)
	}
	defer zero(pepper)
	salt, err := randomBytes(browserSaltLen)
	if err != nil {
		return err
	}
	kf := keysFile{Version: keysFileVersion, KDF: newBrowserPINParams(), Salt: b64(salt), Profiles: map[string]sealedBox{}}
	kek, err := deriveBrowserKEK(pin, s, pepper, salt, kf.KDF)
	if err != nil {
		return err
	}
	defer zero(kek)
	if kf.Verifier, err = sealVerifier(kek, owner); err != nil {
		return err
	}
	data, err := yaml.Marshal(kf)
	if err != nil {
		return fmt.Errorf("cobrowseprofile: encode browser PIN store: %w", err)
	}
	if err := nodevault.WriteFileExclusive(b.keysPath(owner), data, 0o600); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrBrowserPINEnrolled
		}
		return fmt.Errorf("cobrowseprofile: write browser PIN store: %w", err)
	}
	return nil
}

// CreateProfileKey gives profile a fresh random data key wrapped under owner's
// browser PIN and S. It refuses when the profile already has one.
func (b *BrowserPINStore) CreateProfileKey(owner, profile, pin string, s []byte) error {
	if err := validateNames(owner, profile); err != nil {
		return err
	}
	release, err := b.lockOwner(owner)
	if err != nil {
		return err
	}
	defer release()
	kf, kek, err := b.unlockLocked(owner, pin, s)
	if err != nil {
		return err
	}
	defer zero(kek)
	if _, ok := kf.Profiles[profile]; ok {
		return ErrProfileKeyExists
	}
	dk, err := randomBytes(dkLen)
	if err != nil {
		return err
	}
	defer zero(dk)
	box, err := sealBox(kek, dk, wrapAAD(owner, profile))
	if err != nil {
		return err
	}
	kf.Profiles[profile] = box
	return b.writeKeys(owner, kf)
}

// OpenProfile unlocks profile for owner and returns a Handle whose blob is
// sealed under the profile's data key. On any error no handle is returned and
// no plaintext is written.
func (b *BrowserPINStore) OpenProfile(owner, profile, pin string, s []byte) (*Handle, error) {
	if err := validateNames(owner, profile); err != nil {
		return nil, err
	}
	release, err := b.lockOwner(owner)
	if err != nil {
		return nil, err
	}
	kf, kek, err := b.unlockLocked(owner, pin, s)
	release()
	if err != nil {
		return nil, err
	}
	defer zero(kek)
	box, ok := kf.Profiles[profile]
	if !ok {
		return nil, ErrNoProfileKey
	}
	dk, err := openBox(kek, box, wrapAAD(owner, profile))
	if err != nil {
		return nil, ErrBrowserPINCorrupt
	}
	sealer := newDKSealer(dk)
	zero(dk)
	h, err := OpenSealedHandle(b.blobDir(owner), profile, blobContext(owner, profile), sealer)
	if err != nil {
		sealer.Lock()
		return nil, err
	}
	return h, nil
}

// ChangePIN re-wraps every one of owner's data keys under a new PIN with a
// fresh salt, in one atomic write. Blobs are untouched.
func (b *BrowserPINStore) ChangePIN(owner, oldPIN, newPIN string, s []byte) error {
	if err := validateOwner(owner); err != nil {
		return err
	}
	if err := validateBrowserPIN(newPIN); err != nil {
		return err
	}
	release, err := b.lockOwner(owner)
	if err != nil {
		return err
	}
	defer release()
	kf, oldKEK, err := b.unlockLocked(owner, oldPIN, s)
	if err != nil {
		return err
	}
	defer zero(oldKEK)
	pepper, err := nodevault.LoadPepperFile(b.pepperPath())
	if err != nil {
		return ErrBrowserPINCorrupt
	}
	defer zero(pepper)
	salt, err := randomBytes(browserSaltLen)
	if err != nil {
		return err
	}
	params := newBrowserPINParams()
	newKEK, err := deriveBrowserKEK(newPIN, s, pepper, salt, params)
	if err != nil {
		return err
	}
	defer zero(newKEK)
	out := keysFile{Version: keysFileVersion, KDF: params, Salt: b64(salt), Profiles: map[string]sealedBox{}}
	if out.Verifier, err = sealVerifier(newKEK, owner); err != nil {
		return err
	}
	for name, box := range kf.Profiles {
		dk, err := openBox(oldKEK, box, wrapAAD(owner, name))
		if err != nil {
			return ErrBrowserPINCorrupt
		}
		nb, err := sealBox(newKEK, dk, wrapAAD(owner, name))
		zero(dk)
		if err != nil {
			return err
		}
		out.Profiles[name] = nb
	}
	return b.writeKeys(owner, out)
}

// Forget deletes profile's data key wrap and its sealed blob. It needs no PIN
// (the escape hatch for a forgotten PIN) and refuses while a session holds the
// profile. Removing the wrap first crypto-shreds the blob even if the blob
// removal then fails.
func (b *BrowserPINStore) Forget(owner, profile string) error {
	if err := validateNames(owner, profile); err != nil {
		return err
	}
	sp := storePathIn(b.blobDir(owner), profile)
	if err := acquireProfileLock(sp); err != nil {
		return err
	}
	defer releaseProfileLock(sp)
	if b.Enrolled(owner) {
		release, err := b.lockOwner(owner)
		if err != nil {
			return err
		}
		kf, err := b.readKeys(owner)
		if err == nil {
			if _, ok := kf.Profiles[profile]; ok {
				delete(kf.Profiles, profile)
				err = b.writeKeys(owner, kf)
			}
		}
		release()
		if err != nil {
			return err
		}
	}
	if err := os.Remove(sp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cobrowseprofile: forget profile: %w", err)
	}
	return nil
}

// MigrateFromMaster moves a profile sealed today under the node master secret
// to owner's browser PIN. It opens the master-sealed blob once through the
// existing at-rest path, seals the same archive under a fresh data key, writes
// the new blob and then the wrap durably, and only then removes the old blob.
// A crash before the wrap is written leaves the old blob in place and the new
// blob unusable, so the migration can simply be retried.
func (b *BrowserPINStore) MigrateFromMaster(owner, profile, masterSecret, pin string, s []byte) error {
	if err := validateNames(owner, profile); err != nil {
		return err
	}
	old, err := OpenHandle(b.baseDir, profile, masterSecret, nodevault.Open(b.baseDir))
	if err != nil {
		return err
	}
	defer old.Close()
	blob, err := readSealedBlob(old.storePath)
	if errors.Is(err, os.ErrNotExist) {
		return ErrNoMasterProfile
	}
	if err != nil {
		return fmt.Errorf("cobrowseprofile: read master-sealed profile: %w", err)
	}
	plain, err := old.sess.Unseal(old.context, blob)
	if err != nil {
		return fmt.Errorf("cobrowseprofile: unseal master-sealed profile: %w", err)
	}
	defer zero(plain)

	release, err := b.lockOwner(owner)
	if err != nil {
		return err
	}
	defer release()
	kf, kek, err := b.unlockLocked(owner, pin, s)
	if err != nil {
		return err
	}
	defer zero(kek)
	if _, ok := kf.Profiles[profile]; ok {
		return ErrProfileKeyExists
	}
	dk, err := randomBytes(dkLen)
	if err != nil {
		return err
	}
	box, err := sealBox(kek, dk, wrapAAD(owner, profile))
	if err != nil {
		zero(dk)
		return err
	}
	sealer := newDKSealer(dk)
	zero(dk)
	defer sealer.Lock()
	sp := storePathIn(b.blobDir(owner), profile)
	if err := acquireProfileLock(sp); err != nil {
		return err
	}
	defer releaseProfileLock(sp)
	sealed, err := sealer.Seal(blobContext(owner, profile), plain)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(sp, sealed, 0o600); err != nil {
		return fmt.Errorf("cobrowseprofile: write migrated profile: %w", err)
	}
	kf.Profiles[profile] = box
	if err := b.writeKeys(owner, kf); err != nil {
		return err
	}
	if err := os.Remove(old.storePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cobrowseprofile: remove master-sealed profile: %w", err)
	}
	return nil
}

// unlockLocked reads owner's keys and derives the KEK under owner's lockout.
// The caller holds the owner lock. A secret that fails the policy, an empty
// secret or a wrong-length share is refused for free: none can be correct.
func (b *BrowserPINStore) unlockLocked(owner, pin string, s []byte) (keysFile, []byte, error) {
	if validateBrowserPIN(pin) != nil {
		return keysFile{}, nil, ErrBrowserPINWrong
	}
	if err := validateShare(s); err != nil {
		return keysFile{}, nil, err
	}
	kf, err := b.readKeys(owner)
	if err != nil {
		return keysFile{}, nil, err
	}
	salt, err := unb64(kf.Salt)
	if err != nil {
		return keysFile{}, nil, ErrBrowserPINCorrupt
	}
	pepper, err := nodevault.LoadPepperFile(b.pepperPath())
	if err != nil {
		return keysFile{}, nil, ErrBrowserPINCorrupt
	}
	defer zero(pepper)
	lo, _ := b.Lockout(owner)
	var kek []byte
	var kdfErr error
	err = lo.AttemptPrecounted(func() bool {
		k, err := deriveBrowserKEK(pin, s, pepper, salt, kf.KDF)
		if err != nil {
			kdfErr = err
			return false
		}
		if _, err := openBox(k, kf.Verifier, verifierAAD(owner)); err != nil {
			zero(k)
			return false
		}
		kek = k
		return true
	})
	if kdfErr != nil {
		return keysFile{}, nil, ErrBrowserPINCorrupt
	}
	if err != nil {
		if errors.Is(err, nodevault.ErrWrongPIN) {
			return keysFile{}, nil, ErrBrowserPINWrong
		}
		zero(kek)
		return keysFile{}, nil, err
	}
	return kf, kek, nil
}

func (b *BrowserPINStore) readKeys(owner string) (keysFile, error) {
	data, err := os.ReadFile(b.keysPath(owner))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return keysFile{}, ErrBrowserPINNotEnrolled
		}
		return keysFile{}, fmt.Errorf("cobrowseprofile: read browser PIN store: %w", err)
	}
	var kf keysFile
	if yaml.Unmarshal(data, &kf) != nil || kf.Version != keysFileVersion {
		return keysFile{}, ErrBrowserPINCorrupt
	}
	if kf.Profiles == nil {
		kf.Profiles = map[string]sealedBox{}
	}
	for name := range kf.Profiles {
		if validateName(name) != nil {
			return keysFile{}, ErrBrowserPINCorrupt
		}
	}
	return kf, nil
}

func (b *BrowserPINStore) writeKeys(owner string, kf keysFile) error {
	data, err := yaml.Marshal(kf)
	if err != nil {
		return fmt.Errorf("cobrowseprofile: encode browser PIN store: %w", err)
	}
	if err := writeFileAtomic(b.keysPath(owner), data, 0o600); err != nil {
		return fmt.Errorf("cobrowseprofile: write browser PIN store: %w", err)
	}
	return nil
}

// BrowserProfileInfo is what ListProfiles reveals: a name and when its blob
// was last sealed (zero when the profile has a key but was never persisted).
type BrowserProfileInfo struct {
	Name       string
	LastSealed time.Time
}

func validateNames(owner, profile string) error {
	if err := validateOwner(owner); err != nil {
		return err
	}
	return validateName(profile)
}

func deriveBrowserKEK(pin string, s, pepper, salt []byte, p nodevault.KDFParams) ([]byte, error) {
	secret := []byte(pin)
	defer zero(secret)
	stretched, err := nodevault.DeriveSecretKey(secret, pepper, salt, p)
	if err != nil {
		return nil, err
	}
	defer zero(stretched)
	ikm := make([]byte, 0, len(stretched)+len(s))
	ikm = append(ikm, stretched...)
	ikm = append(ikm, s...)
	defer zero(ikm)
	return hkdf.Key(sha256.New, ikm, nil, kekInfo, 32)
}

func lpAppend(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func wrapAAD(owner, profile string) []byte {
	aad := append([]byte(wrapAADLabel), 0)
	aad = lpAppend(aad, owner)
	aad = lpAppend(aad, profile)
	return lpAppend(aad, wrapVersion)
}

func verifierAAD(owner string) []byte {
	return lpAppend(append([]byte(verifierAADLabel), 0), owner)
}

func blobContext(owner, profile string) string {
	return blobContextPrefix + owner + "/" + profile
}

func sealVerifier(kek []byte, owner string) (sealedBox, error) {
	v, err := randomBytes(32)
	if err != nil {
		return sealedBox{}, err
	}
	defer zero(v)
	return sealBox(kek, v, verifierAAD(owner))
}

func gcmFor(key []byte) (cipher.AEAD, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("cobrowseprofile: cipher setup failed")
	}
	return cipher.NewGCM(blk)
}

func sealBox(key, plaintext, aad []byte) (sealedBox, error) {
	g, err := gcmFor(key)
	if err != nil {
		return sealedBox{}, err
	}
	nonce, err := randomBytes(g.NonceSize())
	if err != nil {
		return sealedBox{}, err
	}
	return sealedBox{Nonce: b64(nonce), Sealed: b64(g.Seal(nil, nonce, plaintext, aad))}, nil
}

func openBox(key []byte, box sealedBox, aad []byte) ([]byte, error) {
	g, err := gcmFor(key)
	if err != nil {
		return nil, err
	}
	nonce, err := unb64(box.Nonce)
	if err != nil || len(nonce) != g.NonceSize() {
		return nil, ErrBrowserPINCorrupt
	}
	ct, err := unb64(box.Sealed)
	if err != nil {
		return nil, ErrBrowserPINCorrupt
	}
	pt, err := g.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, ErrBrowserPINWrong
	}
	return pt, nil
}

// dkSealer implements Sealer over one profile's data key.
type dkSealer struct {
	mu sync.Mutex
	dk []byte
}

func newDKSealer(dk []byte) *dkSealer { return &dkSealer{dk: append([]byte(nil), dk...)} }

func (d *dkSealer) Seal(context string, plaintext []byte) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dk == nil {
		return nil, nodevault.ErrLocked
	}
	g, err := gcmFor(d.dk)
	if err != nil {
		return nil, err
	}
	nonce, err := randomBytes(g.NonceSize())
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, 1+len(nonce)+len(plaintext)+g.Overhead())
	out = append(out, dkSealerVersion)
	out = append(out, nonce...)
	return g.Seal(out, nonce, plaintext, []byte(context)), nil
}

func (d *dkSealer) Unseal(context string, blob []byte) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dk == nil {
		return nil, nodevault.ErrLocked
	}
	g, err := gcmFor(d.dk)
	if err != nil {
		return nil, err
	}
	if len(blob) < 1+g.NonceSize()+g.Overhead() || blob[0] != dkSealerVersion {
		return nil, errors.New("cobrowseprofile: sealed profile is malformed")
	}
	pt, err := g.Open(nil, blob[1:1+g.NonceSize()], blob[1+g.NonceSize():], []byte(context))
	if err != nil {
		return nil, errors.New("cobrowseprofile: sealed profile failed authentication")
	}
	return pt, nil
}

func (d *dkSealer) Lock() {
	d.mu.Lock()
	defer d.mu.Unlock()
	zero(d.dk)
	d.dk = nil
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return nil, fmt.Errorf("cobrowseprofile: random: %w", err)
	}
	return b, nil
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func unb64(s string) ([]byte, error) { return base64.StdEncoding.DecodeString(s) }

// sortedProfileNames returns the profile names of kf in order.
func sortedProfileNames(kf keysFile) []string {
	names := make([]string, 0, len(kf.Profiles))
	for n := range kf.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
