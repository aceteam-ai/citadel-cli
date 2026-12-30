// Package cirunner implements the node half of the native CI runner role.
package cirunner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
)

const ModuleName = "ci-runner"

func IsModuleSource(source string) bool {
	s := strings.TrimSpace(source)
	return s == ModuleName || s == "native:"+ModuleName
}

const (
	RoleNone       = "none"
	RoleRunner     = "runner"
	RoleARC        = "arc"
	MaxJobsCeiling = 8
)

type Policy struct {
	Role    string
	Enabled bool
	Pools   []string
	MaxJobs int
	Site    string
	Repos   []string
	Image   string
	Guards  string
	Quirks  string
	// Thermal is the enforced thermal guard (nil when the policy has none).
	Thermal *ThermalGuard
	// OwnerIdle is guards.owner_active.idle_minutes: how long the desktop's
	// user must have been away before a slot may arm. Zero means the policy
	// sets no idle guard, which a shared desktop refuses. It is enforced only
	// on a shared desktop (ControllerConfig.SharedDesktop). The other guards
	// in Guards are carried but not yet enforced.
	OwnerIdle time.Duration
}

// MaxOwnerIdleMinutes bounds guards.owner_active.idle_minutes (one day).
const MaxOwnerIdleMinutes = 24 * 60

var (
	poolRe  = regexp.MustCompile(`^arc-runner-[a-z0-9][a-z0-9-]{0,40}$`)
	siteRe  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	repoRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	imageRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*@sha256:[a-f0-9]{64}$`)
)

// Strict wire types make new control-plane policy fields fail closed until
// the node understands them. Only the thermal guard is enforced so far; the
// other guards are carried but not acted on.
type policyWire struct {
	Role        string      `json:"role"`
	Enabled     bool        `json:"enabled"`
	Pools       []string    `json:"pools"`
	MaxJobs     int         `json:"max_jobs"`
	Site        string      `json:"site"`
	Repos       []string    `json:"repos"`
	RunnerImage string      `json:"runner_image,omitempty"`
	Guards      *guardsWire `json:"guards,omitempty"`
	Quirks      *quirksWire `json:"quirks,omitempty"`
}

type guardsWire struct {
	Thermal *struct {
		CPUMax    int  `json:"cpu_max_c"`
		CPUResume int  `json:"cpu_resume_c"`
		GPUMax    int  `json:"gpu_max_c"`
		GPUResume int  `json:"gpu_resume_c"`
		Required  bool `json:"required"`
	} `json:"thermal,omitempty"`
	OwnerActive *struct {
		IdleMinutes int `json:"idle_minutes"`
	} `json:"owner_active,omitempty"`
	GPUWorkload *struct {
		PausePools []string `json:"pause_pools"`
	} `json:"gpu_workload,omitempty"`
	MemoryHeadroomGB float64 `json:"memory_headroom_gb,omitempty"`
	Windows          []struct {
		Start      string `json:"start"`
		End        string `json:"end"`
		Reason     string `json:"reason"`
		Recurrence string `json:"recurrence"`
	} `json:"windows,omitempty"`
	DrainDeadlineMinutes int `json:"drain_deadline_minutes,omitempty"`
}

type quirksWire struct {
	AppArmor string `json:"apparmor,omitempty"`
}

func decodeStrict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("trailing policy JSON")
	}
	return nil
}

// ParsePolicy reads the versioned desired-module config. The broker owns
// authorization; node-side validation prevents malformed rows from arming.
func ParsePolicy(config map[string]string) (Policy, error) {
	if len(config) != 2 || config["policy_version"] != "1" || config["policy"] == "" {
		return Policy{}, fmt.Errorf("ci-runner policy: expected policy_version 1 and policy JSON only")
	}
	var w policyWire
	if err := decodeStrict([]byte(config["policy"]), &w); err != nil {
		return Policy{}, fmt.Errorf("ci-runner policy: invalid policy JSON: %w", err)
	}
	if w.Role != RoleNone && w.Role != RoleRunner && w.Role != RoleARC {
		return Policy{}, fmt.Errorf("ci-runner policy: invalid role")
	}
	if w.MaxJobs < 1 || w.MaxJobs > MaxJobsCeiling {
		return Policy{}, fmt.Errorf("ci-runner policy: invalid max_jobs")
	}
	if !siteRe.MatchString(w.Site) {
		return Policy{}, fmt.Errorf("ci-runner policy: invalid site")
	}
	if len(w.Pools) > 16 || len(w.Repos) > 16 {
		return Policy{}, fmt.Errorf("ci-runner policy: too many pools or repos")
	}
	for _, name := range w.Pools {
		if !poolRe.MatchString(name) {
			return Policy{}, fmt.Errorf("ci-runner policy: invalid pool")
		}
	}
	for _, name := range w.Repos {
		if !repoRe.MatchString(name) {
			return Policy{}, fmt.Errorf("ci-runner policy: invalid repo")
		}
	}
	if w.RunnerImage != "" && !imageRe.MatchString(w.RunnerImage) {
		return Policy{}, fmt.Errorf("ci-runner policy: runner_image must be pinned by sha256 digest")
	}
	if w.Role == RoleRunner && (len(w.Pools) == 0 || len(w.Repos) == 0) {
		return Policy{}, fmt.Errorf("ci-runner policy: runner role needs pools and repos")
	}
	if w.Role == RoleARC && len(w.Pools) == 0 {
		return Policy{}, fmt.Errorf("ci-runner policy: arc role needs pools")
	}
	p := Policy{Role: w.Role, Enabled: w.Enabled, Pools: w.Pools, MaxJobs: w.MaxJobs, Site: w.Site, Repos: w.Repos, Image: w.RunnerImage}
	if w.Guards != nil && w.Guards.Thermal != nil {
		t := w.Guards.Thermal
		p.Thermal = &ThermalGuard{CPUMax: t.CPUMax, CPUResume: t.CPUResume, GPUMax: t.GPUMax, GPUResume: t.GPUResume, Required: t.Required}
		if err := p.Thermal.validate(); err != nil {
			return Policy{}, err
		}
	}
	if w.Guards != nil && w.Guards.OwnerActive != nil {
		m := w.Guards.OwnerActive.IdleMinutes
		if m < 0 || m > MaxOwnerIdleMinutes {
			return Policy{}, fmt.Errorf("ci-runner policy: invalid owner_active idle_minutes")
		}
		p.OwnerIdle = time.Duration(m) * time.Minute
	}
	var raw map[string]json.RawMessage
	_ = json.Unmarshal([]byte(config["policy"]), &raw)
	p.Guards = string(raw["guards"])
	p.Quirks = string(raw["quirks"])
	return p, nil
}

func (p Policy) RunsSlots() bool {
	return p.Role == RoleRunner && p.Enabled && p.MaxJobs > 0 && len(p.Pools) > 0 && len(p.Repos) > 0
}
func (p Policy) RunnerImage() string {
	if p.Image != "" {
		return p.Image
	}
	return DefaultRunnerImage
}
