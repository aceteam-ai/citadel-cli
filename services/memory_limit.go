// services/memory_limit.go
//
// aceteam-ai/citadel-cli#2171: per-service memory cap for the llama-server
// engine containers. A large model loaded on a shared host should only be able
// to fail itself, never the host's other workloads, so the manifest field
// `memory_limit:` (for example "20g") becomes the container's mem_limit AND its
// memswap_limit, the same value, which leaves the container no swap.
//
// The templates read one variable for both keys:
//
//	mem_limit: ${CITADEL_<SVC>_MEM_LIMIT:-0}
//	memswap_limit: ${CITADEL_<SVC>_MEM_LIMIT:-0}
//
// Unset (or explicitly empty), both resolve to 0, which compose and the engine
// treat as "no limit": the container runs exactly as before. MemoryLimitComposeEnv
// always leaves exactly one entry for the variable (explicitly empty when the
// manifest sets none), so an ambient shell or .env value cannot cap or uncap an
// engine the operator did not configure.
package services

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// memoryLimitEnv maps each service that honors `memory_limit` to its compose
// variable. Every other service refuses the field.
var memoryLimitEnv = map[string]string{
	"llamacpp":   "CITADEL_LLAMACPP_MEM_LIMIT",
	"bonsai":     "CITADEL_BONSAI_MEM_LIMIT",
	"llamampere": "CITADEL_LLAMAMPERE_MEM_LIMIT",
}

const (
	// MinMemoryLimitBytes is the smallest cap accepted. A smaller one cannot
	// hold llama-server plus any model and is almost certainly a unit mistake.
	MinMemoryLimitBytes int64 = 512 << 20
	// maxMemoryLimitBytes bounds the parsed value well below int64 overflow.
	maxMemoryLimitBytes int64 = 1 << 50
)

// reMemoryLimit accepts a positive integer with a required binary unit:
// m, g or t, optionally followed by "b" or "ib" (case-insensitive), as in
// 512m, 20g, 20G, 20GB or 20GiB. The unit is required so a bare number is
// never read as bytes by mistake.
var reMemoryLimit = regexp.MustCompile(`^([1-9][0-9]{0,6})([mMgGtT])([iI]?[bB])?$`)

// MemoryLimitEnvVarName returns the compose variable a service reads its
// memory cap from, and whether the service honors `memory_limit` at all.
func MemoryLimitEnvVarName(service string) (string, bool) {
	v, ok := memoryLimitEnv[service]
	return v, ok
}

// MemoryLimitServices lists the services that honor `memory_limit`, sorted.
func MemoryLimitServices() []string {
	names := make([]string, 0, len(memoryLimitEnv))
	for name := range memoryLimitEnv {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// MemoryLimitComposeValue is the exact compose value a template uses for both
// mem_limit and memswap_limit of a service that honors the field.
func MemoryLimitComposeValue(service string) (string, bool) {
	name, ok := MemoryLimitEnvVarName(service)
	if !ok {
		return "", false
	}
	return "${" + name + ":-0}", true
}

// IsConditionalMemoryLimit reports whether a compose mem_limit or
// memswap_limit value is one of the Citadel memory-cap interpolations above.
// Such a value is no limit at all unless the manifest sets memory_limit, so a
// caller that derives requirements from the compose file (the rootless cgroup
// controller preflight, the RAM-isolation override) must not treat it as a
// declared limit; the start paths add the requirement themselves when the
// manifest sets a cap.
func IsConditionalMemoryLimit(value any) bool {
	s, ok := value.(string)
	if !ok {
		return false
	}
	s = strings.TrimSpace(s)
	for _, name := range memoryLimitEnv {
		if s == "${"+name+":-0}" {
			return true
		}
	}
	return false
}

// ParseMemoryLimit validates a manifest memory_limit value for service and
// returns it in bytes. An empty value returns 0 and no error (no cap).
func ParseMemoryLimit(service, value string) (int64, error) {
	if value == "" {
		return 0, nil
	}
	if _, ok := MemoryLimitEnvVarName(service); !ok {
		return 0, fmt.Errorf("memory_limit is not supported for %s (supported: %s)", service, strings.Join(MemoryLimitServices(), ", "))
	}
	m := reMemoryLimit.FindStringSubmatch(value)
	if m == nil {
		return 0, fmt.Errorf("memory_limit %q for %s must be a whole number with a unit of m, g or t (for example 512m or 20g)", value, service)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("memory_limit %q for %s: %w", value, service, err)
	}
	shift := map[string]uint{"m": 20, "g": 30, "t": 40}[strings.ToLower(m[2])]
	if n > maxMemoryLimitBytes>>shift {
		return 0, fmt.Errorf("memory_limit %q for %s is too large", value, service)
	}
	bytes := n << shift
	if bytes < MinMemoryLimitBytes {
		return 0, fmt.Errorf("memory_limit %q for %s is below the 512m minimum", value, service)
	}
	return bytes, nil
}

// MemoryLimitComposeEnv returns env with exactly one CITADEL_<SVC>_MEM_LIMIT
// entry at the end for a service that honors `memory_limit`, after removing
// every inherited duplicate: the validated cap in bytes, or an explicit empty
// value when the manifest sets none. It does not mutate env.
//
// An invalid value returns the same safe, explicit-empty environment plus an
// error: strict callers refuse the start, best-effort callers log the error and
// proceed uncapped, and in neither case can an ambient value reach compose.
//
// For a service that does not honor the field, env is returned unchanged, with
// an error only when the manifest nevertheless sets memory_limit.
func MemoryLimitComposeEnv(env []string, service, value string) ([]string, error) {
	name, ok := MemoryLimitEnvVarName(service)
	bytes, err := ParseMemoryLimit(service, value)
	if !ok {
		return env, err
	}
	rendered := ""
	if err == nil && bytes > 0 {
		rendered = strconv.FormatInt(bytes, 10)
	}
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if key != name {
			out = append(out, entry)
		}
	}
	return append(out, name+"="+rendered), err
}

// ComposeConsumesMemoryLimit reports whether the named service in a compose
// file sets both mem_limit and memswap_limit to its memory-cap interpolation.
// A hand-edited or stale materialized file that lacks either would silently
// ignore (or half apply, leaving swap) the manifest cap, so the start paths
// refuse instead. Content that does not parse is reported as not consuming it.
func ComposeConsumesMemoryLimit(composeContent, service string) bool {
	want, ok := MemoryLimitComposeValue(service)
	if !ok {
		return false
	}
	var doc struct {
		Services map[string]struct {
			MemLimit     any `yaml:"mem_limit"`
			MemswapLimit any `yaml:"memswap_limit"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(composeContent), &doc); err != nil {
		return false
	}
	svc, ok := doc.Services[service]
	if !ok {
		return false
	}
	a, aok := svc.MemLimit.(string)
	b, bok := svc.MemswapLimit.(string)
	return aok && bok && strings.TrimSpace(a) == want && strings.TrimSpace(b) == want
}
