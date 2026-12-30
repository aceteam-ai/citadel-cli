// Package appexplore is the app explorer engine: it walks an app's screens
// through a Driver, records what it found in map.json, and never acts on an
// element its safety gate refuses.
package appexplore

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// MaxProfileBytes bounds a profile.yaml.
const MaxProfileBytes = 64 << 10

// Start modes.
const (
	// StartLaunch launches the app at the start of the run.
	StartLaunch = "launch"
	// StartResume explores the app as it is now, without launching it, so a
	// person can sign in first.
	StartResume = "resume"
)

// PermissionPrompts decides how system permission prompts are answered.
// The default answer is "Don't Allow".
type PermissionPrompts struct {
	// Allow lists case-insensitive substrings of a prompt's text that are
	// answered with Allow (for example "camera").
	Allow []string `yaml:"allow"`
}

// Profile is a parsed profile.yaml.
type Profile struct {
	BundleID           string            `yaml:"bundle_id"`
	Platform           string            `yaml:"platform"`
	Start              string            `yaml:"start"`
	RequiresHumanLogin bool              `yaml:"requires_human_login"`
	LoginMarker        string            `yaml:"login_marker"`
	Fixtures           map[string]string `yaml:"fixtures"`
	DenyExtra          []string          `yaml:"deny_extra"`
	// AllowOverride lists exact element labels (case-insensitive) that the
	// deny list lets through. It never permits typing into a secure field.
	AllowOverride     []string          `yaml:"allow_override"`
	PermissionPrompts PermissionPrompts `yaml:"permission_prompts"`
}

var (
	bundleIDPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,254}$`)
	fixtureKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

// ParseProfile decodes a profile strictly: unknown keys and trailing
// documents are refused.
func ParseProfile(r io.Reader) (*Profile, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxProfileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("appexplore: read profile: %w", err)
	}
	if len(raw) > MaxProfileBytes {
		return nil, fmt.Errorf("appexplore: profile over %d bytes", MaxProfileBytes)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var p Profile
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("appexplore: parse profile: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("appexplore: profile has more than one document")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// LoadProfile reads and parses a profile file.
func LoadProfile(path string) (*Profile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("appexplore: open profile: %w", err)
	}
	defer f.Close()
	return ParseProfile(f)
}

// Validate checks a profile and fills defaults.
func (p *Profile) Validate() error {
	if !bundleIDPattern.MatchString(p.BundleID) {
		return fmt.Errorf("appexplore: invalid bundle_id %q", p.BundleID)
	}
	if p.Platform != "ios" {
		return fmt.Errorf("appexplore: platform must be ios, got %q", p.Platform)
	}
	switch p.Start {
	case "":
		p.Start = StartLaunch
	case StartLaunch, StartResume:
	default:
		return fmt.Errorf("appexplore: start must be %s or %s, got %q", StartLaunch, StartResume, p.Start)
	}
	if p.RequiresHumanLogin && strings.TrimSpace(p.LoginMarker) == "" {
		return errors.New("appexplore: requires_human_login needs a login_marker")
	}
	for k := range p.Fixtures {
		if !fixtureKeyPattern.MatchString(k) {
			return fmt.Errorf("appexplore: invalid fixture key %q", k)
		}
	}
	for _, d := range p.DenyExtra {
		if len(words(d)) == 0 {
			return fmt.Errorf("appexplore: empty deny_extra entry %q", d)
		}
	}
	for _, a := range p.PermissionPrompts.Allow {
		if strings.TrimSpace(a) == "" {
			return errors.New("appexplore: empty permission_prompts.allow entry")
		}
	}
	return nil
}

// FixtureKeys returns the fixture keys in sorted order.
func (p *Profile) FixtureKeys() []string {
	keys := make([]string, 0, len(p.Fixtures))
	for k := range p.Fixtures {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
