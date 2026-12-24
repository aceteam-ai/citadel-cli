package nodevault

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/crypto/argon2"
)

// Exported KDF and pepper building blocks for a second secret store that uses
// the vault's construction without being the vault (citadel-cli#2594: the
// per-person browser PIN in internal/cobrowseprofile). The master vault itself
// keeps using its unexported helpers; nothing here changes its behavior.

// PepperLen is the size of a node-held pepper file.
const PepperLen = pepperLen

// KDFParams is the Argon2id cost recorded with a wrap, so a later default
// change never breaks an existing store.
type KDFParams struct {
	Time    uint32 `yaml:"time"`
	Memory  uint32 `yaml:"memory"`
	Threads uint8  `yaml:"threads"`
	KeyLen  uint32 `yaml:"key_len"`
}

// DefaultKDFParams is the vault's own Argon2id parameter set.
func DefaultKDFParams() KDFParams {
	p := defaultArgonParams()
	return KDFParams{Time: p.Time, Memory: p.Memory, Threads: p.Threads, KeyLen: p.KeyLen}
}

func (p KDFParams) internal() argonParams {
	return argonParams{Time: p.Time, Memory: p.Memory, Threads: p.Threads, KeyLen: p.KeyLen}
}

// ErrBadKDFParams reports stored KDF parameters that cannot be used. It never
// carries the parameters' secret inputs.
var ErrBadKDFParams = errors.New("nodevault: invalid KDF parameters")

// DeriveSecretKey runs Argon2id over secret||pepper with salt, exactly as the
// vault derives its KEK. The parameters are validated first (the library
// panics on some zero values). The caller owns and zeroes secret; the returned
// key is the caller's to zero.
func DeriveSecretKey(secret, pepper, salt []byte, p KDFParams) ([]byte, error) {
	ip := p.internal()
	if ip.validate() != nil {
		return nil, ErrBadKDFParams
	}
	if len(pepper) != pepperLen {
		return nil, ErrBadKDFParams
	}
	input := make([]byte, 0, len(secret)+len(pepper))
	input = append(input, secret...)
	input = append(input, pepper...)
	defer zero(input)
	return argon2.IDKey(input, salt, ip.Time, ip.Memory, ip.Threads, ip.KeyLen), nil
}

// LoadPepperFile reads a pepper file and checks its length.
func LoadPepperFile(path string) ([]byte, error) {
	p, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(p) != pepperLen {
		zero(p)
		return nil, fmt.Errorf("nodevault: pepper has wrong length %d", len(p))
	}
	return p, nil
}

// LoadOrCreatePepperFile returns the pepper at path, creating it 0600 (in a
// 0700 directory) when absent. Creation is exclusive: two racing creators
// converge on one file, so a pepper already used to wrap a key is never
// replaced.
func LoadOrCreatePepperFile(path string) ([]byte, error) {
	if p, err := LoadPepperFile(path); err == nil {
		return p, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	pepper := make([]byte, pepperLen)
	if _, err := io.ReadFull(rand.Reader, pepper); err != nil {
		return nil, fmt.Errorf("nodevault: generate pepper: %w", err)
	}
	defer zero(pepper)
	if err := WriteFileExclusive(path, pepper, 0o600); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return LoadPepperFile(path)
}

// WriteFileExclusive writes data to a synced temp file in path's directory and
// links it into place only if path does not exist yet, so the result is both
// complete and never replaces an existing file. An existing path is
// os.ErrExist.
func WriteFileExclusive(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("nodevault: create dir: %w", err)
	}
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("nodevault: temp file: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return fmt.Errorf("nodevault: chmod temp: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("nodevault: write temp: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("nodevault: sync temp: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("nodevault: close temp: %w", err)
	}
	if err := os.Link(tmp, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return os.ErrExist
		}
		return fmt.Errorf("nodevault: link: %w", err)
	}
	return nil
}
