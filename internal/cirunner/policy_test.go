package cirunner

import (
	"strings"
	"testing"
)

func TestParsePolicyDefaultsAndLists(t *testing.T) {
	p, err := ParsePolicy(map[string]string{
		KeyPools: "arc-runner-set, arc-runner-medium,arc-runner-set",
		KeySite:  "home",
		KeyRepos: "aceteam-ai/aceteam",
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Role != RoleRunner || !p.Enabled || p.MaxJobs != 1 {
		t.Fatalf("defaults: %+v", p)
	}
	if strings.Join(p.Pools, ",") != "arc-runner-set,arc-runner-medium" {
		t.Fatalf("pools not deduped in order: %v", p.Pools)
	}
	if !p.RunsSlots() || p.RunnerImage() != DefaultRunnerImage {
		t.Fatalf("runs slots %v image %s", p.RunsSlots(), p.RunnerImage())
	}
}

func TestParsePolicyRejects(t *testing.T) {
	cases := map[string]map[string]string{
		"unknown key":       {KeyPools: "a", "max_job": "2"},
		"bad role":          {KeyRole: "root"},
		"bad enabled":       {KeyEnabled: "yes please"},
		"max jobs too high": {KeyPools: "a", KeyMaxJobs: "99"},
		"negative max jobs": {KeyPools: "a", KeyMaxJobs: "-1"},
		"bad pool":          {KeyPools: "a b"},
		"bad repo":          {KeyPools: "a", KeyRepos: "not-a-repo"},
		"bad site":          {KeyPools: "a", KeySite: "Home Lab"},
		"unpinned image":    {KeyPools: "a", KeyImage: "ghcr.io/actions/actions-runner:latest"},
		"guards not json":   {KeyPools: "a", KeyGuards: "{"},
		"enabled no pools":  {KeyEnabled: "true"},
	}
	for name, cfg := range cases {
		if _, err := ParsePolicy(cfg); err == nil {
			t.Errorf("%s: accepted %v", name, cfg)
		}
	}
}

func TestParsePolicyDisabledNeedsNoPools(t *testing.T) {
	p, err := ParsePolicy(map[string]string{KeyEnabled: "false"})
	if err != nil {
		t.Fatal(err)
	}
	if p.RunsSlots() {
		t.Fatal("a disabled policy must run no slots")
	}
	p, err = ParsePolicy(map[string]string{KeyRole: RoleARC})
	if err != nil {
		t.Fatal(err)
	}
	if p.RunsSlots() {
		t.Fatal("an arc member runs no slots on the node")
	}
}

func TestIsModuleSource(t *testing.T) {
	for _, s := range []string{"ci-runner", " ci-runner ", "native:ci-runner"} {
		if !IsModuleSource(s) {
			t.Errorf("%q should be the native module", s)
		}
	}
	for _, s := range []string{"owner/ci-runner", "ci-runner-x", ""} {
		if IsModuleSource(s) {
			t.Errorf("%q should not be the native module", s)
		}
	}
}

func TestBudgetForTakesLargestPool(t *testing.T) {
	if b := BudgetFor([]string{"arc-runner-set"}); b != lightBudget {
		t.Fatalf("light: %+v", b)
	}
	if b := BudgetFor([]string{"arc-runner-set", "arc-runner-build"}); b != buildBudget {
		t.Fatalf("build: %+v", b)
	}
	if b := BudgetFor([]string{"some-new-pool"}); b != lightBudget {
		t.Fatalf("unknown pool must get the smallest budget: %+v", b)
	}
}

func TestPolicyHashTracksLabels(t *testing.T) {
	a, _ := ParsePolicy(map[string]string{KeyPools: "arc-runner-set", KeySite: "home"})
	b, _ := ParsePolicy(map[string]string{KeyPools: "arc-runner-set", KeySite: "home", KeyMaxJobs: "2"})
	c, _ := ParsePolicy(map[string]string{KeyPools: "arc-runner-medium", KeySite: "home"})
	if a.Hash() != b.Hash() {
		t.Fatal("max_jobs does not change a slot's registration")
	}
	if a.Hash() == c.Hash() {
		t.Fatal("a pool change must change the hash")
	}
}
