package cirunner

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Legacy names here keep the controller rig inputs concise; policyConfig
// converts them to the versioned wire shape used by production.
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

func policyConfig(fields map[string]string) map[string]string {
	w := map[string]any{"role": RoleRunner, "enabled": true, "pools": []string{"arc-runner-set"}, "max_jobs": 1, "site": "test", "repos": []string{"example/project"}}
	for k, v := range fields {
		switch k {
		case KeyPools, KeyRepos:
			w[k] = strings.Split(v, ",")
		case KeyMaxJobs:
			var n int
			_, _ = fmt.Sscan(v, &n)
			w[k] = n
		case KeyEnabled:
			w[k] = v == "true"
		case KeyGuards, KeyQuirks:
			var x any
			_ = json.Unmarshal([]byte(v), &x)
			w[k] = x
		default:
			w[k] = v
		}
	}
	b, _ := json.Marshal(w)
	return map[string]string{"policy_version": "1", "policy": string(b)}
}

func TestParsePolicyTyped(t *testing.T) {
	p, err := ParsePolicy(policyConfig(map[string]string{KeyPools: "arc-runner-set,arc-runner-medium", KeySite: "test"}))
	if err != nil {
		t.Fatal(err)
	}
	if !p.RunsSlots() || p.MaxJobs != 1 || len(p.Pools) != 2 || p.Repos[0] != "example/project" {
		t.Fatalf("policy: %+v", p)
	}
	if p.RunnerImage() != DefaultRunnerImage {
		t.Fatal("default image")
	}
}

func TestParsePolicyRejects(t *testing.T) {
	base := policyConfig(nil)
	cases := map[string]map[string]string{
		"flat":           {"role": "runner", "pools": "arc-runner-set"},
		"version":        {"policy_version": "2", "policy": base["policy"]},
		"unknown outer":  {"policy_version": "1", "policy": base["policy"], "extra": "x"},
		"unknown inner":  {"policy_version": "1", "policy": strings.Replace(base["policy"], `"role":`, `"extra":1,"role":`, 1)},
		"unknown guard":  {"policy_version": "1", "policy": strings.Replace(base["policy"], `"role":`, `"guards":{"unknown":1},"role":`, 1)},
		"bad role":       policyConfig(map[string]string{KeyRole: "root"}),
		"bad pool":       policyConfig(map[string]string{KeyPools: "wrong-pool"}),
		"bad repo":       policyConfig(map[string]string{KeyRepos: "wrong"}),
		"bad site":       policyConfig(map[string]string{KeySite: "Home Lab"}),
		"no repo":        policyConfig(map[string]string{KeyRepos: ""}),
		"unpinned image": policyConfig(map[string]string{KeyImage: "runner:latest"}),
	}
	for name, cfg := range cases {
		if _, err := ParsePolicy(cfg); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestParsePolicyDisabled(t *testing.T) {
	p, err := ParsePolicy(policyConfig(map[string]string{KeyEnabled: "false"}))
	if err != nil || p.RunsSlots() {
		t.Fatalf("disabled: %+v %v", p, err)
	}
}

func TestIsModuleSource(t *testing.T) {
	for _, s := range []string{"ci-runner", " ci-runner ", "native:ci-runner"} {
		if !IsModuleSource(s) {
			t.Errorf("%q", s)
		}
	}
	for _, s := range []string{"owner/ci-runner", "ci-runner-x", ""} {
		if IsModuleSource(s) {
			t.Errorf("%q", s)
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
}

func TestPolicyHashTracksLabels(t *testing.T) {
	a, _ := ParsePolicy(policyConfig(nil))
	b, _ := ParsePolicy(policyConfig(map[string]string{KeyMaxJobs: "2"}))
	c, _ := ParsePolicy(policyConfig(map[string]string{KeyPools: "arc-runner-medium"}))
	if a.Hash() != b.Hash() {
		t.Fatal("max_jobs changed registration hash")
	}
	if a.Hash() == c.Hash() {
		t.Fatal("pool did not change registration hash")
	}
}
