package housekeeping

import (
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
)

const MaxPolicyBytes = 64 << 10
const MaxPolicyTargets = 16

// Policy declares explicit roots for an advisory plan. It is not a cleanup
// permit, and the roots are never copied into the public plan receipt.
type Policy struct {
	Version int            `json:"version"`
	Targets []PolicyTarget `json:"targets"`
}

type PolicyTarget struct {
	ID              string `json:"id"`
	Kind            string `json:"kind"`
	Root            string `json:"root"`
	MinimumAgeHours int    `json:"minimum_age_hours,omitempty"`
	KeepFreeBytes   uint64 `json:"keep_free_bytes,omitempty"`
}

// ReadPolicy accepts a single bounded JSON configuration document. Every
// target must name an absolute root; invalid input never echoes its contents.
func ReadPolicy(r io.Reader) (Policy, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxPolicyBytes+1))
	if err != nil || len(data) > MaxPolicyBytes {
		return Policy{}, ErrInput
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var policy Policy
	if decoder.Decode(&policy) != nil || decoder.Decode(new(any)) != io.EOF ||
		policy.Version != 1 || len(policy.Targets) == 0 || len(policy.Targets) > MaxPolicyTargets {
		return Policy{}, ErrInput
	}
	input := Input{Version: 1, Targets: make([]Target, 0, len(policy.Targets))}
	roots := make([]string, 0, len(policy.Targets))
	for _, target := range policy.Targets {
		if !filepath.IsAbs(target.Root) || filepath.Clean(target.Root) != target.Root {
			return Policy{}, ErrInput
		}
		for _, prior := range roots {
			if policyRootsOverlap(prior, target.Root) {
				return Policy{}, ErrInput
			}
		}
		roots = append(roots, target.Root)
		input.Targets = append(input.Targets, Target{
			ID: target.ID, Kind: target.Kind,
			MinimumAgeHours: target.MinimumAgeHours, KeepFreeBytes: target.KeepFreeBytes,
		})
	}
	if validate(input) != nil {
		return Policy{}, ErrInput
	}
	return policy, nil
}

// Overlapping declarations can count the same bytes twice in one plan. This
// lexical check does not prove that bind mounts or other aliases are distinct.
func policyRootsOverlap(a, b string) bool {
	for _, pair := range [][2]string{{a, b}, {b, a}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))) {
			return true
		}
	}
	return false
}
