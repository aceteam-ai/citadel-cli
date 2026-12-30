package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/agentsprobe"
	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
)

type fakeProbe struct {
	byBinary map[string]agentsprobe.BinaryProbe
	calls    []string
	opts     []agentsprobe.Options
}

func (f *fakeProbe) probe(_ context.Context, binary string, opts agentsprobe.Options) (agentsprobe.BinaryProbe, error) {
	f.calls = append(f.calls, binary)
	f.opts = append(f.opts, opts)
	return f.byBinary[binary], nil
}

func harnessTestDeps(t *testing.T, uid int, resolve func() (agentsprobe.Target, error), f *fakeProbe) harnessListDeps {
	t.Helper()
	return harnessListDeps{
		registry: harnessregistry.Default,
		uid:      func() int { return uid },
		resolve:  resolve,
		probe:    f.probe,
	}
}

func noResolve(t *testing.T) func() (agentsprobe.Target, error) {
	return func() (agentsprobe.Target, error) {
		t.Error("the target must not be resolved for a non-root caller")
		return agentsprobe.Target{}, nil
	}
}

func runHarnessList(t *testing.T, d harnessListDeps, args ...string) string {
	t.Helper()
	c := newHarnessListCommand(d)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(args)
	if err := c.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("harness list: %v\n%s", err, out.String())
	}
	return out.String()
}

func TestHarnessListTableAndJSONWithFakeProbe(t *testing.T) {
	f := &fakeProbe{byBinary: map[string]agentsprobe.BinaryProbe{
		"opencode": {Installed: true, Version: "1.19.6"}, // tested
		"qwen":     {Installed: true, Version: "7.7.7"},  // not in the tested list
		// claude, pi, codex: not installed
	}}
	d := harnessTestDeps(t, 1000, noResolve(t), f)

	table := runHarnessList(t, d)
	for _, want := range []string{"ID", "TESTED_VERSIONS", "not_installed", "openai_responses", "unsupported", "VERIFY ("} {
		if !strings.Contains(table, want) {
			t.Errorf("table missing %q:\n%s", want, table)
		}
	}

	for _, re := range []string{`opencode\s+true\s+1\.19\.6\s+1\.19\.6\s+tested\s`, `qwen\s+true\s+7\.7\.7\s+0\.29\.2\s+untested\s`,
		`antigravity\s+false\s+-\s+1\.5\.25\s+not_installed\s+none\s+seat\s+unsupported\s`,
		`claude\s+false\s+-\s+2\.1\.334\s+not_installed\s+anthropic_messages\s+gateway\s+unverified\s`} {
		if !regexp.MustCompile(re).MatchString(table) {
			t.Errorf("table row does not match %s:\n%s", re, table)
		}
	}

	var got struct {
		SchemaVersion int `json:"schema_version"`
		Harnesses     []struct {
			ID               string   `json:"id"`
			Installed        bool     `json:"installed"`
			InstalledVersion string   `json:"installed_version"`
			TestedVersions   []string `json:"tested_versions"`
			VersionStatus    string   `json:"version_status"`
			Wire             string   `json:"wire"`
			Gateway          string   `json:"gateway"`
			Auth             string   `json:"auth"`
			ACP              bool     `json:"acp"`
			VerifyStatus     string   `json:"verify_status"`
		} `json:"harnesses"`
	}
	if err := json.Unmarshal([]byte(runHarnessList(t, d, "--json")), &got); err != nil {
		t.Fatal(err)
	}
	if got.SchemaVersion != 1 || len(got.Harnesses) != 6 {
		t.Fatalf("json = %+v", got)
	}
	by := map[string]int{}
	for i, h := range got.Harnesses {
		by[h.ID] = i
	}
	oc := got.Harnesses[by["opencode"]]
	if !oc.Installed || oc.InstalledVersion != "1.19.6" || oc.VersionStatus != "tested" || len(oc.TestedVersions) != 1 || oc.Wire != "openai_chat" || oc.Gateway != "unverified" {
		t.Errorf("opencode = %+v", oc)
	}
	if a := got.Harnesses[by["antigravity"]]; a.Auth != "seat" || !a.ACP || a.Wire != "none" || a.Gateway != "unsupported" {
		t.Errorf("antigravity = %+v", a)
	}
	if c := got.Harnesses[by["claude"]]; c.Auth != "gateway" || c.ACP {
		t.Errorf("claude auth/acp = %q/%v, want the gateway default", c.Auth, c.ACP)
	}
	if q := got.Harnesses[by["qwen"]]; q.VersionStatus != "untested" || q.InstalledVersion != "7.7.7" {
		t.Errorf("qwen = %+v", q)
	}
	if c := got.Harnesses[by["claude"]]; c.Installed || c.VersionStatus != "not_installed" || c.VerifyStatus != "verify" {
		t.Errorf("claude = %+v", c)
	}
}

func TestHarnessListAsRootDropsToTargetAndNeverUsesRootEnvironment(t *testing.T) {
	f := &fakeProbe{byBinary: map[string]agentsprobe.BinaryProbe{}}
	resolve := func() (agentsprobe.Target, error) {
		return agentsprobe.Target{Username: "owner", UID: 1234, GID: 5678, HomeDir: "/home/owner", PathEnv: "/home/owner/.npm-global/bin"}, nil
	}
	runHarnessList(t, harnessTestDeps(t, 0, resolve, f))
	if len(f.calls) != 6 {
		t.Fatalf("probed %d binaries, want 6", len(f.calls))
	}
	for i, o := range f.opts {
		if o.DropTo == nil || o.DropTo.UID != 1234 || o.PathEnv != "/home/owner/.npm-global/bin" {
			t.Errorf("probe %d ran without the drop: %+v", i, o)
		}
	}
}

func TestHarnessListAsRootWithUnresolvedTargetRunsNothing(t *testing.T) {
	f := &fakeProbe{}
	resolve := func() (agentsprobe.Target, error) { return agentsprobe.Target{}, errors.New("no such user") }
	out := runHarnessList(t, harnessTestDeps(t, 0, resolve, f), "--json")
	if len(f.calls) != 0 {
		t.Fatalf("root with no resolvable target exec'd %v", f.calls)
	}
	if !strings.Contains(out, `"version_status": "unprobed"`) || !strings.Contains(out, "nothing was run") {
		t.Errorf("output does not report the refusal:\n%s", out)
	}
	if strings.Contains(out, "no such user") {
		t.Error("resolver error text leaked into the output")
	}
}

func TestHarnessCommandIsRegistered(t *testing.T) {
	c, _, err := rootCmd.Find([]string{"harness", "list"})
	if err != nil || c == nil || c.Name() != "list" {
		t.Fatalf("harness list not registered: %v", err)
	}
	if c.Flags().Lookup("json") == nil {
		t.Error("no --json flag")
	}
}

// The shipped binary has exactly one top-level `harness` group, and both the
// list command and every seat leaf resolve through it. A second root
// `harness` command would make one of the two groups unreachable.
func TestHarnessSeatAndListResolveOnRealRoot(t *testing.T) {
	groups := 0
	for _, c := range rootCmd.Commands() {
		if c.Name() == "harness" {
			groups++
		}
	}
	if groups != 1 {
		t.Fatalf("rootCmd has %d top-level harness commands, want 1", groups)
	}
	if c, _, err := rootCmd.Find([]string{"harness", "list"}); err != nil || c.CommandPath() != "citadel harness list" {
		t.Fatalf("harness list resolved to %v (%v)", c, err)
	}
	for _, leaf := range []string{"init", "list", "add", "enable", "disable", "remove"} {
		c, _, err := rootCmd.Find([]string{"harness", "seat", leaf})
		if err != nil || c.CommandPath() != "citadel harness seat "+leaf || c.RunE == nil || !isHarnessLocalCLI(c) {
			t.Fatalf("harness seat %s resolved to %v (%v)", leaf, c, err)
		}
	}
}
