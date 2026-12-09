package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

const streamSettingsFile = "stream.yaml"

// MaxStreamSettingsEntries bounds every list in stream.yaml.
const MaxStreamSettingsEntries = 256

// StreamSettings is the node-local allowlist for stream sources. Nothing in
// a stream definition can widen it: a definition naming a path, bind or
// sender outside it is refused on the node, whatever the cloud says.
//
//   - AllowedPaths: absolute file paths a file source may read. An entry
//     ending in "/" allows every file directly or indirectly under it.
//   - SyslogBinds: non-loopback addresses a syslog listener may bind.
//     Loopback binds need no entry.
//   - SyslogSources: sender prefixes accepted on a non-loopback listener.
//     A non-loopback listener with no entry here refuses every sender.
type StreamSettings struct {
	AllowedPaths  []string `yaml:"allowed_paths,omitempty"`
	SyslogBinds   []string `yaml:"syslog_binds,omitempty"`
	SyslogSources []string `yaml:"syslog_sources,omitempty"`
}

// LoadStreamSettingsStrict reads stream.yaml. A missing file is an empty
// allowlist; a file that cannot be read or does not validate is an error, so
// a damaged allowlist never reads as a wider one.
func LoadStreamSettingsStrict(configDir string) (*StreamSettings, error) {
	s := &StreamSettings{}
	data, err := os.ReadFile(filepath.Join(configDir, streamSettingsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read stream settings: %w", err)
	}
	if err := yaml.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("parse stream settings: %w", err)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s, nil
}

// Validate refuses relative or unclean paths, unparsable addresses and
// oversized lists.
func (s *StreamSettings) Validate() error {
	if len(s.AllowedPaths) > MaxStreamSettingsEntries || len(s.SyslogBinds) > MaxStreamSettingsEntries || len(s.SyslogSources) > MaxStreamSettingsEntries {
		return errors.New("stream settings list exceeds its limit")
	}
	for _, p := range s.AllowedPaths {
		if !ValidStreamPathEntry(p) {
			return fmt.Errorf("stream allowed path %q must be absolute and clean", p)
		}
	}
	for _, b := range s.SyslogBinds {
		if _, err := netip.ParseAddr(b); err != nil {
			return fmt.Errorf("stream syslog bind %q is not an IP address", b)
		}
	}
	for _, p := range s.SyslogSources {
		if _, err := netip.ParsePrefix(p); err != nil {
			return fmt.Errorf("stream syslog source %q is not a CIDR prefix", p)
		}
	}
	return nil
}

// ValidStreamPathEntry reports whether p is an absolute, clean path, with an
// optional trailing "/" marking a directory entry.
func ValidStreamPathEntry(p string) bool {
	if len(p) < 2 || len(p) > 4096 || !filepath.IsAbs(p) {
		return false
	}
	body := p
	if body[len(body)-1] == '/' {
		body = body[:len(body)-1]
	}
	return body != "" && filepath.Clean(body) == body && filepath.ToSlash(body) == body
}

// SaveStreamSettings validates and atomically replaces stream.yaml (0600).
func SaveStreamSettings(configDir string, s *StreamSettings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := yaml.Marshal(s)
	if err != nil {
		return fmt.Errorf("marshal stream settings: %w", err)
	}
	final := filepath.Join(configDir, streamSettingsFile)
	tmp, err := os.CreateTemp(configDir, streamSettingsFile+".tmp-*")
	if err != nil {
		return fmt.Errorf("create stream settings temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return fmt.Errorf("chmod stream settings: %w", err)
	}
	if err := keepOwner(tmp, final); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write stream settings: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync stream settings: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close stream settings: %w", err)
	}
	return os.Rename(tmp.Name(), final)
}
