package housekeeping

import (
	"strings"
	"testing"
)

func TestReadPolicyRequiresBoundedExplicitRoots(t *testing.T) {
	valid := `{"version":1,"targets":[{"id":"cache","kind":"scratch","root":"/fixture/cache","minimum_age_hours":24,"keep_free_bytes":100}]}`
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
		valid + valid,
		strings.Repeat(" ", MaxPolicyBytes+1),
	} {
		if _, err := ReadPolicy(strings.NewReader(input)); err != ErrInput {
			t.Fatalf("accepted invalid policy: %q, %v", input[:min(len(input), 100)], err)
		}
	}
}
