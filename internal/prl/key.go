package prl

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
)

// KeyBytes is the key length.
const KeyBytes = 32

const (
	domainFingerprint = "citadel-prl-v1/key-fingerprint"
	domainDet         = "citadel-prl-v1/deterministic"
	domainCLK         = "citadel-prl-v1/clk"
	domainBlock       = "citadel-prl-v1/block"
)

var keyNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Key is a loaded matching key. It has no exported field and no String method
// that could print the bytes.
type Key struct {
	b [KeyBytes]byte
}

// GoString keeps %#v from printing the key bytes.
func (k *Key) GoString() string { return "prl.Key{}" }

// String keeps %v and %s from printing the key bytes.
func (k *Key) String() string { return "prl.Key{}" }

func (k *Key) derive(domain string) []byte {
	m := hmac.New(sha256.New, k.b[:])
	m.Write([]byte(domain))
	return m.Sum(nil)
}

// Fingerprint is the first 16 bytes, hex, of HMAC-SHA256(key, fixed constant).
func (k *Key) Fingerprint() string {
	return hex.EncodeToString(k.derive(domainFingerprint)[:16])
}

// KeyFromBytes builds a key from exactly KeyBytes bytes (test vectors).
func KeyFromBytes(b []byte) (*Key, error) {
	if len(b) != KeyBytes {
		return nil, ErrKeyUnsafe
	}
	k := &Key{}
	copy(k.b[:], b)
	return k, nil
}

// ValidateKeyName checks a key name. The name becomes a file name.
func ValidateKeyName(name string) error {
	if !keyNamePattern.MatchString(name) {
		return ErrKeyName
	}
	return nil
}

func keyPath(dir, name string) (string, error) {
	if err := ValidateKeyName(name); err != nil {
		return "", err
	}
	return filepath.Join(dir, name+".key"), nil
}

// ensureKeyDir creates dir owner-only and refuses a symlink or a directory
// group or other can write.
func ensureKeyDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("prl: create key directory: %w", err)
	}
	return checkKeyDir(dir)
}

func checkKeyDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ErrKeyMissing
		}
		return fmt.Errorf("prl: key directory: %w", err)
	}
	if !info.IsDir() {
		return ErrKeyUnsafe
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return ErrKeyUnsafe
	}
	return nil
}

// GenerateKey writes a new random key under dir, mode 0600, and returns its
// fingerprint. An existing key is never overwritten (ErrKeyExists).
func GenerateKey(dir, name string) (string, error) {
	path, err := keyPath(dir, name)
	if err != nil {
		return "", err
	}
	if err := ensureKeyDir(dir); err != nil {
		return "", err
	}
	k := &Key{}
	if _, err := io.ReadFull(rand.Reader, k.b[:]); err != nil {
		return "", fmt.Errorf("prl: read randomness: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".keygen-*")
	if err != nil {
		return "", fmt.Errorf("prl: create key: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", fmt.Errorf("prl: chmod key: %w", err)
	}
	if _, err := tmp.Write(k.b[:]); err != nil {
		tmp.Close()
		return "", fmt.Errorf("prl: write key: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", fmt.Errorf("prl: sync key: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("prl: close key: %w", err)
	}
	// A hard link publishes the key only if the name is free, so a concurrent
	// or earlier key is never replaced.
	if err := os.Link(tmpName, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", ErrKeyExists
		}
		return "", fmt.Errorf("prl: publish key: %w", err)
	}
	return k.Fingerprint(), nil
}

// LoadKey opens the named key. A missing key is ErrKeyMissing; a symlink, a
// non-regular file, a group or other readable file or a wrong size is
// ErrKeyUnsafe.
func LoadKey(dir, name string) (*Key, error) {
	path, err := keyPath(dir, name)
	if err != nil {
		return nil, err
	}
	if err := checkKeyDir(dir); err != nil {
		return nil, err
	}
	before, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrKeyMissing
		}
		return nil, fmt.Errorf("prl: stat key: %w", err)
	}
	if !before.Mode().IsRegular() {
		return nil, ErrKeyUnsafe
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("prl: open key: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("prl: stat key: %w", err)
	}
	if !info.Mode().IsRegular() || !os.SameFile(before, info) || info.Size() != KeyBytes {
		return nil, ErrKeyUnsafe
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, ErrKeyUnsafe
	}
	k := &Key{}
	if _, err := io.ReadFull(f, k.b[:]); err != nil {
		return nil, ErrKeyUnsafe
	}
	return k, nil
}
