package housekeeping

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadPolicyRequiresBoundedExplicitRoots(t *testing.T) {
	data, err := json.Marshal(Policy{Version: 1, Targets: []PolicyTarget{{
		ID: "cache", Kind: "scratch", Root: filepath.Join(t.TempDir(), "cache"),
		MinimumAgeHours: 24, KeepFreeBytes: 100,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	valid := string(data)
	policy, err := ReadPolicy(strings.NewReader(valid))
	if err != nil || len(policy.Targets) != 1 || policy.Targets[0].MinimumAgeHours != 24 {
		t.Fatalf("valid policy refused: %+v, %v", policy, err)
	}
	for _, input := range []string{
		`{"version":1,"targets":[]}`,
		`{"version":1,"targets":[{"id":"cache","kind":"scratch","root":"relative"}]}`,
		`{"version":1,"targets":[{"id":"cache","kind":"scratch","root":"/a","unexpected":1}]}`,
		`{"version":1,"targets":[{"id":"cache","kind":"scratch","root":"/a"},{"id":"cache","kind":"scratch","root":"/b"}]}`,
		`{"version":1,"targets":[{"id":"cache","kind":"invalid","root":"/a"}]}`,
		`{"version":1,"version":2,"targets":[{"id":"cache","kind":"scratch","root":"/a"}]}`,
		`{"version":1,"targets":[{"id":"cache","kind":"scratch","root":"/a","root":"/b"}]}`,
		`{"version":1,"targets":[{"id":"cache","kind":"scratch","root":"/a","ROOT":"/b"}]}`,
		`{"version":1,"targets":[{"id":"cache","kind":"scratch","root":"/a","minimum_age_hours":24,"minimum_age_hours":1}]}`,
		valid + valid,
		strings.Repeat(" ", MaxPolicyBytes+1),
	} {
		if _, err := ReadPolicy(strings.NewReader(input)); err != ErrInput {
			t.Fatalf("accepted invalid policy: %q, %v", input[:min(len(input), 100)], err)
		}
	}
	for _, kind := range []string{"model_cache", "module_store", "data_directory", "container_images"} {
		data, err := json.Marshal(Policy{Version: 1, Targets: []PolicyTarget{{
			ID: "protected", Kind: kind, Root: filepath.Join(t.TempDir(), "cache"),
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPolicy(strings.NewReader(string(data))); err != ErrInput {
			t.Fatalf("accepted protected policy target %q: %v", kind, err)
		}
	}
	base := t.TempDir()
	for _, roots := range [][]string{
		{base, base},
		{base, filepath.Join(base, "nested")},
		{filepath.Join(base, "nested"), base},
	} {
		data, err := json.Marshal(Policy{Version: 1, Targets: []PolicyTarget{
			{ID: "first", Kind: "scratch", Root: roots[0]},
			{ID: "second", Kind: "scratch", Root: roots[1]},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ReadPolicy(strings.NewReader(string(data))); err != ErrInput {
			t.Fatalf("accepted overlapping roots: %v", err)
		}
	}
}
