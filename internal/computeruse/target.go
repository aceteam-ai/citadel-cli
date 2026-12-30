// Package computeruse holds the node side of the NOCA computer-use runtime.
// This slice (S7.1) is the target registry, the local permission gate and the
// readiness check. It runs no model and no container.
//
// The package never resolves the node config dir itself: cmd passes it in, so
// tests use t.TempDir() and never touch a real node.
package computeruse

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/config"
)

// Default controller ports on the guest, per upstream deployment docs.
const (
	DefaultComputerPort = 8000
	DefaultBrowserPort  = 8001
	DefaultTerminalPort = 8002
	maxRecordBytes      = 64 << 10
)

var (
	aliasRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	hostRE  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
	pinRE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Target is one operator-prepared guest. The token itself is never stored
// here, only the path of the owner-only file that holds it.
type Target struct {
	Alias          string `json:"alias"`
	Address        string `json:"address"`
	ComputerPort   int    `json:"computer_port"`
	BrowserPort    int    `json:"browser_port"`
	TerminalPort   int    `json:"terminal_port"`
	LeafSPKISHA256 string `json:"leaf_spki_sha256"`
	TokenFile      string `json:"token_file"`
}

// NormalizePin accepts a SHA-256 of the leaf's public key as hex, optionally
// prefixed "sha256:" or colon separated, and returns lower-case hex.
func NormalizePin(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "sha256:")
	return strings.ReplaceAll(s, ":", "")
}

// Validate is the one rule for what a target may name. The address and ports
// come only from the operator's local command, never from a job or an agent.
func (t Target) Validate() error {
	if !aliasRE.MatchString(t.Alias) {
		return errors.New("alias must be 1-32 characters of a-z, 0-9, '.', '_' or '-'")
	}
	if _, err := netip.ParseAddr(t.Address); err != nil && !hostRE.MatchString(t.Address) {
		return errors.New("address must be an IP address or a host name without a port")
	}
	seen := map[int]bool{}
	for _, p := range []int{t.ComputerPort, t.BrowserPort, t.TerminalPort} {
		if p < 1 || p > 65535 || seen[p] {
			return errors.New("the three controller ports must be distinct values from 1 to 65535")
		}
		seen[p] = true
	}
	if !pinRE.MatchString(t.LeafSPKISHA256) {
		return errors.New("the pin must be the SHA-256 of the guest leaf public key (64 hex characters)")
	}
	if !filepath.IsAbs(t.TokenFile) || filepath.Clean(t.TokenFile) != t.TokenFile {
		return errors.New("the token file must be a clean absolute path")
	}
	return nil
}

// ErrPermissionOff is returned while the local computer_use permission is off.
var ErrPermissionOff = errors.New("computer use is off on this node; turn it on with: citadel permission computer-use enable")

// Allowed is the gate for target add and check. It loads permissions strictly,
// so an unreadable file reads as off, and it also refuses on a co-browse-only
// setup PC. The default is off and only a local command turns it on.
func Allowed(permissionsDir string) error {
	p, err := config.LoadPermissionsStrict(permissionsDir)
	if err != nil {
		return errors.New("node permission settings are unreadable; computer use stays off")
	}
	if config.SetupPostureActive(permissionsDir) {
		return errors.New("this PC is in the co-browse-only setup posture; computer use is off")
	}
	if !p.ComputerUse {
		return ErrPermissionOff
	}
	return nil
}

// Registry stores one owner-only JSON record per target under
// <config dir>/computer-use/targets.
type Registry struct{ dir string }

func NewRegistry(configDir string) Registry {
	return Registry{dir: filepath.Join(configDir, "computer-use", "targets")}
}

func (r Registry) prepare() error {
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return fmt.Errorf("create target registry: %w", err)
	}
	return r.checkDir()
}

func (r Registry) checkDir() error {
	info, err := os.Lstat(r.dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("target registry path is not a directory")
	}
	if err := checkPrivate(info); err != nil {
		return fmt.Errorf("target registry %w", err)
	}
	return nil
}

func (r Registry) path(alias string) (string, error) {
	if !aliasRE.MatchString(alias) {
		return "", errors.New("invalid target alias")
	}
	return filepath.Join(r.dir, alias+".json"), nil
}

// Add validates and stores a new target. An existing alias is refused.
func (r Registry) Add(t Target) error {
	if err := t.Validate(); err != nil {
		return err
	}
	if err := r.prepare(); err != nil {
		return err
	}
	path, _ := r.path(t.Alias)
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("target %q already exists; remove it first", t.Alias)
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(r.dir, ".target-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Get loads one target strictly: owner-only file, no unknown fields, valid.
func (r Registry) Get(alias string) (Target, error) {
	path, err := r.path(alias)
	if err != nil {
		return Target{}, err
	}
	if err := r.checkDir(); err != nil {
		return Target{}, err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Target{}, fmt.Errorf("no target named %q", alias)
	}
	if err != nil {
		return Target{}, err
	}
	if !info.Mode().IsRegular() {
		return Target{}, fmt.Errorf("target %q is not a regular file", alias)
	}
	if err := checkPrivate(info); err != nil {
		return Target{}, fmt.Errorf("target %q %w", alias, err)
	}
	if info.Size() > maxRecordBytes {
		return Target{}, fmt.Errorf("target %q record is too large", alias)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Target{}, err
	}
	var t Target
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil || dec.More() {
		return Target{}, fmt.Errorf("target %q record is damaged", alias)
	}
	if err := t.Validate(); err != nil || t.Alias != alias {
		return Target{}, fmt.Errorf("target %q record is invalid", alias)
	}
	return t, nil
}

// List returns every stored target by alias. A damaged record is an error
// rather than being skipped, so it cannot hide.
func (r Registry) List() ([]Target, error) {
	if err := r.checkDir(); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		return nil, err
	}
	var out []Target
	for _, e := range entries {
		alias, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		t, err := r.Get(alias)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Alias < out[j].Alias })
	return out, nil
}

// Remove deletes one target record. It never touches the token file.
func (r Registry) Remove(alias string) error {
	path, err := r.path(alias)
	if err != nil {
		return err
	}
	if err := os.Remove(path); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("no target named %q", alias)
	} else if err != nil {
		return err
	}
	return nil
}
