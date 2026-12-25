package localmodels

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

// File names inside the local model state directory.
const (
	HostStateFileName = "host.json"
	HostKeyFileName   = "host-key"
	HostLockFileName  = "host.lock"
	// HostControlKeyFileName holds the key for the host's /control routes
	// (unload, hold, release). It is never shown to apps, which get only
	// HostKeyFileName's key.
	HostControlKeyFileName = "host-control-key"
)

const maxHostStateBytes = 4 << 10

// HostState is what a running model host publishes for local readers, such
// as discovery and `citadel chat`. It names the key file, never the key.
type HostState struct {
	Version int    `json:"version"`
	PID     int    `json:"pid"`
	Port    int    `json:"port"`
	Model   string `json:"model"`
	KeyFile string `json:"key_file"`
}

// Endpoint is the OpenAI-compatible base URL.
func (s HostState) Endpoint() string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", s.Port)
}

func (s HostState) validate() error {
	if s.Version != 1 || s.PID <= 0 || s.Port < 1 || s.Port > 65535 ||
		!ValidModelAlias(s.Model) || !filepath.IsAbs(s.KeyFile) {
		return fmt.Errorf("invalid model host state")
	}
	return nil
}

// WriteHostState publishes state atomically as an owner-only file.
func WriteHostState(dir string, state HostState) error {
	if err := state.validate(); err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writePrivateFileAtomic(dir, HostStateFileName, data)
}

// ReadHostState reads a published state file. A missing file is returned
// as an os.IsNotExist error; a file another user could write is refused.
func ReadHostState(dir string) (HostState, error) {
	path := filepath.Join(dir, HostStateFileName)
	if err := platform.ValidatePrivateFile(path); err != nil {
		return HostState{}, err
	}
	data, err := readBounded(path, maxHostStateBytes)
	if err != nil {
		return HostState{}, err
	}
	var state HostState
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&state); err != nil {
		return HostState{}, fmt.Errorf("invalid model host state: %w", err)
	}
	if err := state.validate(); err != nil {
		return HostState{}, err
	}
	return state, nil
}

// ReadHostKey reads an owner-only key file written by EnsureHostKey.
func ReadHostKey(path string) (string, error) {
	if err := platform.ValidatePrivateFile(path); err != nil {
		return "", err
	}
	data, err := readBounded(path, 256)
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(data))
	if raw, err := hex.DecodeString(key); err != nil || len(raw) != 32 {
		return "", fmt.Errorf("invalid model host key file")
	}
	return key, nil
}

// EnsureHostKey returns the stable endpoint key, creating it on first use so
// a connected app keeps working across host restarts.
func EnsureHostKey(dir string) (string, string, error) {
	return ensureKeyFile(dir, HostKeyFileName)
}

// RotateHostControlKey creates a new key for each host launch. Only this OS
// user's own tools read it. The caller must hold the host lock while rotating.
func RotateHostControlKey(dir string) (string, string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", "", err
	}
	key := hex.EncodeToString(random[:])
	if err := writePrivateFileAtomic(dir, HostControlKeyFileName, []byte(key+"\n")); err != nil {
		return "", "", err
	}
	return key, filepath.Join(dir, HostControlKeyFileName), nil
}

func ensureKeyFile(dir, name string) (string, string, error) {
	path := filepath.Join(dir, name)
	key, err := ReadHostKey(path)
	if err == nil {
		return key, path, nil
	}
	if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
		return "", "", fmt.Errorf("model host key %s: %w", name, err)
	}
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", "", err
	}
	key = hex.EncodeToString(random[:])
	if err := writePrivateFileAtomic(dir, name, []byte(key+"\n")); err != nil {
		return "", "", err
	}
	return key, path, nil
}

func readBounded(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is too large", filepath.Base(path))
	}
	return data, nil
}

func writePrivateFileAtomic(dir, name string, data []byte) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("model state directory must be absolute")
	}
	temp, err := os.CreateTemp(dir, "."+name+"-")
	if err != nil {
		return err
	}
	path := temp.Name()
	fail := func(err error) error {
		_ = temp.Close()
		_ = os.Remove(path)
		return err
	}
	if err := platform.SecurePrivateFile(path); err != nil {
		return fail(err)
	}
	if _, err := temp.Write(data); err != nil {
		return fail(err)
	}
	if err := temp.Sync(); err != nil {
		return fail(err)
	}
	if err := temp.Close(); err != nil {
		return fail(err)
	}
	if err := os.Rename(path, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}
