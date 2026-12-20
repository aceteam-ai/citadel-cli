// Package cirunner is the node half of the Citadel-managed CI runner role
// (citadel-cli#1532, slice S1 #1536).
//
// Three processes take part, each with one job:
//
//   - The control plane owns the policy (a desired-module row keyed
//     ModuleName) and the runner broker that mints single-use JIT runner
//     configs. Nodes never hold a registration credential.
//   - The worker (the node's `citadel work`, running as the worker account)
//     converges the policy as a native module, asks the broker for one JIT
//     config per warm slot, and hands it to the supervisor over the handoff
//     socket. It never runs a CI container itself.
//   - The supervisor (`citadel ci-runner serve`, running as the dedicated CI
//     account) runs one ephemeral runner container per slot under that
//     account's rootless Podman, and reports slot state and per-job facts back
//     over the same socket.
//
// The JIT config lives only in process memory and on the runner container's
// stdin. It is never written to disk, never placed in argv or in the engine's
// stored container config, and never logged.
package cirunner

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ModuleName is the desired-module key (and requested source) of the native
// ci-runner module. A catalog module can never use this name: the module
// adapter routes it to the native adapter before any catalog resolution.
const ModuleName = "ci-runner"

// IsModuleSource reports whether a desired-module source (or key) names the
// native ci-runner module.
func IsModuleSource(source string) bool {
	s := strings.TrimSpace(source)
	return s == ModuleName || s == "native:"+ModuleName
}

// Policy roles (design section 2). S1 implements RoleRunner only; RoleARC is
// accepted and reported but runs nothing on the node (the cluster reconciler
// owns ARC members, S3).
const (
	RoleNone   = "none"
	RoleRunner = "runner"
	RoleARC    = "arc"
)

// Policy config keys on the desired-module row. The row's config is a flat
// string map (fabric DesiredModule.config), so list values are comma
// separated and nested blocks (guards, quirks) travel as JSON text that S1
// carries but does not act on.
const (
	KeyRole    = "role"
	KeyEnabled = "enabled"
	KeyPools   = "pools"
	KeyMaxJobs = "max_jobs"
	KeySite    = "site"
	KeyRepos   = "repos"
	KeyGuards  = "guards"
	KeyQuirks  = "quirks"
	KeyImage   = "runner_image"
)

// MaxJobsCeiling bounds max_jobs on one node regardless of policy. The
// supervisor enforces its own cap as well (SupervisorConfig.MaxSlots).
const MaxJobsCeiling = 8

// Policy is the parsed ci-runner desired-module config.
type Policy struct {
	Role    string
	Enabled bool
	Pools   []string
	MaxJobs int
	Site    string
	Repos   []string
	// Image overrides the default runner image. It must be pinned by digest.
	Image string
	// Guards and Quirks are carried verbatim for S2/S3; S1 does not act on them.
	Guards string
	Quirks string
}

var (
	poolRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	siteRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	repoRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$`)
	imageRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*@sha256:[a-f0-9]{64}$`)
)

// ParsePolicy validates a desired-module config map. Unknown keys are
// rejected so a typo in the control plane does not silently mean "default".
func ParsePolicy(config map[string]string) (Policy, error) {
	p := Policy{Role: RoleRunner, Enabled: true, MaxJobs: 1}
	known := map[string]bool{
		KeyRole: true, KeyEnabled: true, KeyPools: true, KeyMaxJobs: true, KeySite: true,
		KeyRepos: true, KeyGuards: true, KeyQuirks: true, KeyImage: true,
	}
	keys := make([]string, 0, len(config))
	for k := range config {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !known[k] {
			return Policy{}, fmt.Errorf("ci-runner policy: unknown key %q", k)
		}
	}
	if v, ok := config[KeyRole]; ok {
		switch r := strings.TrimSpace(v); r {
		case RoleNone, RoleRunner, RoleARC:
			p.Role = r
		default:
			return Policy{}, fmt.Errorf("ci-runner policy: role %q is not one of none, runner, arc", v)
		}
	}
	if v, ok := config[KeyEnabled]; ok {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return Policy{}, fmt.Errorf("ci-runner policy: enabled %q is not a boolean", v)
		}
		p.Enabled = b
	}
	if v, ok := config[KeyMaxJobs]; ok {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 0 || n > MaxJobsCeiling {
			return Policy{}, fmt.Errorf("ci-runner policy: max_jobs %q must be an integer from 0 to %d", v, MaxJobsCeiling)
		}
		p.MaxJobs = n
	}
	pools, err := splitList(config[KeyPools], poolRe, "pool")
	if err != nil {
		return Policy{}, err
	}
	p.Pools = pools
	repos, err := splitList(config[KeyRepos], repoRe, "repo")
	if err != nil {
		return Policy{}, err
	}
	p.Repos = repos
	if v := strings.TrimSpace(config[KeySite]); v != "" {
		if !siteRe.MatchString(v) {
			return Policy{}, fmt.Errorf("ci-runner policy: site %q is not a lowercase label", v)
		}
		p.Site = v
	}
	if v := strings.TrimSpace(config[KeyImage]); v != "" {
		if !imageRe.MatchString(v) {
			return Policy{}, fmt.Errorf("ci-runner policy: runner_image must be pinned by sha256 digest")
		}
		p.Image = v
	}
	for _, k := range []string{KeyGuards, KeyQuirks} {
		v := strings.TrimSpace(config[k])
		if v != "" && !json.Valid([]byte(v)) {
			return Policy{}, fmt.Errorf("ci-runner policy: %s is not valid JSON", k)
		}
	}
	p.Guards = strings.TrimSpace(config[KeyGuards])
	p.Quirks = strings.TrimSpace(config[KeyQuirks])
	if p.Role == RoleRunner && p.Enabled && p.MaxJobs > 0 && len(p.Pools) == 0 {
		return Policy{}, fmt.Errorf("ci-runner policy: an enabled runner role needs at least one pool")
	}
	return p, nil
}

// RunsSlots reports whether this policy asks the node to run runner slots.
func (p Policy) RunsSlots() bool {
	return p.Role == RoleRunner && p.Enabled && p.MaxJobs > 0 && len(p.Pools) > 0
}

// RunnerImage returns the image slots run: the policy override or the
// ARC-pinned default.
func (p Policy) RunnerImage() string {
	if p.Image != "" {
		return p.Image
	}
	return DefaultRunnerImage
}

func splitList(raw string, re *regexp.Regexp, what string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		v := strings.TrimSpace(part)
		if v == "" {
			continue
		}
		if !re.MatchString(v) {
			return nil, fmt.Errorf("ci-runner policy: %s %q is not a valid name", what, v)
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out, nil
}
