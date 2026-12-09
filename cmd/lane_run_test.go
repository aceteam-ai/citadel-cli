//go:build linux || darwin

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/harnessregistry"
	"github.com/aceteam-ai/citadel-cli/internal/lanerun"
)

const laneRunProfileYAML = `version: 1
profiles:
  - name: lane-a
    class: quarantined
    harness: claude
    model: synthetic-model-1
    credential_ref: lane-a-key
    private_repo: false
    keep_repo_instructions: false
    protected_paths: [go.mod]
    caps:
      max_wall_seconds: 60
      max_log_bytes: 1048576
      max_worktree_bytes: 104857600
      max_patch_bytes: 65536
      max_report_bytes: 16384
      max_changed_files: 20
    repo:
      toolchain: go
      size_cap_bytes: 104857600
      offline: true
`

// laneRunSupportedRegistry is the embedded registry with claude marked
// supported (the shipped one has no supported entry yet).
func laneRunSupportedRegistry(t *testing.T) *harnessregistry.Registry {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(harnessregistry.EmbeddedJSON(), &m); err != nil {
		t.Fatal(err)
	}
	for _, h := range m["harnesses"].([]any) {
		e := h.(map[string]any)
		if e["id"] == "claude" {
			e["gateway"].(map[string]any)["status"] = "supported"
			e["config_isolation"].(map[string]any)["disable_project_config"] = map[string]any{"kind": "not_applicable"}
		}
	}
	raw, _ := json.Marshal(m)
	reg, err := harnessregistry.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func laneRunFixture(t *testing.T) (dir, task, bundle string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, lanerun.ProfileFileName), []byte(laneRunProfileYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	task = filepath.Join(dir, "task.txt")
	bundle = filepath.Join(dir, "repo.bundle")
	for _, p := range []string{task, bundle} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, task, bundle
}

func runLaneRunCmd(d laneRunDeps, args ...string) (string, error) {
	c := newLaneRunCommand(d)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(args)
	err := c.ExecuteContext(context.Background())
	return out.String(), err
}

func TestLaneRunRefusesTheShippedRegistryBecauseNoHarnessIsSupportedYet(t *testing.T) {
	dir, task, bundle := laneRunFixture(t)
	called := false
	d := explicitLaneRunDeps(t)
	d.registry = harnessregistry.Default
	d.run = func(context.Context, lanerun.Deps, lanerun.Profile, lanerun.Task) (*lanerun.Result, error) {
		called = true
		return nil, nil
	}
	_, err := runLaneRunCmd(d, "--profile", "lane-a", "--task-file", task, "--bundle", bundle, "--base", strings.Repeat("a", 40), "--profiles-dir", dir, "--outbox", filepath.Join(dir, "out"))
	if err == nil || !strings.Contains(err.Error(), string(lanerun.ReasonGatewayWireUnsupported)) {
		t.Fatalf("got %v", err)
	}
	if called {
		t.Fatal("a run started for an unsupported harness")
	}
}

func TestLaneRunPrintsTheOutcomeAndFailsForAnUnpublishableRun(t *testing.T) {
	dir, task, bundle := laneRunFixture(t)
	reg := laneRunSupportedRegistry(t)
	var gotTask lanerun.Task
	var gotDeps lanerun.Deps
	outcome := lanerun.OutcomeSuccess
	d := laneRunDeps{
		registry:    func() (*harnessregistry.Registry, error) { return reg, nil },
		profilesDir: func() string { return dir },
		outboxRoot:  func() string { return filepath.Join(dir, "default-out") },
		gateway:     lanerun.UnwiredGateway{},
		run: func(_ context.Context, deps lanerun.Deps, p lanerun.Profile, tk lanerun.Task) (*lanerun.Result, error) {
			gotTask, gotDeps = tk, deps
			return &lanerun.Result{RunID: "lane-0123456789abcdef", OutboxDir: filepath.Join(deps.OutboxRoot, "lane-0123456789abcdef"),
				Record: lanerun.RunRecord{Outcome: outcome, OutcomeClass: lanerun.ClassOf(outcome), Publishable: lanerun.Publishable(outcome)}}, nil
		},
	}
	args := []string{"--profile", "lane-a", "--task-file", task, "--bundle", bundle, "--base", strings.Repeat("b", 40)}
	out, err := runLaneRunCmd(d, args...)
	if err != nil || !strings.Contains(out, "lane-0123456789abcdef: success") {
		t.Fatalf("out %q err %v", out, err)
	}
	if gotTask.Text != "x" || gotTask.Base != strings.Repeat("b", 40) || !filepath.IsAbs(gotTask.Bundle) {
		t.Fatalf("task = %+v", gotTask)
	}
	if gotDeps.OutboxRoot != filepath.Join(dir, "default-out") {
		t.Fatalf("outbox root = %q", gotDeps.OutboxRoot)
	}
	out, err = runLaneRunCmd(d, append(args, "--json")...)
	var rec lanerun.RunRecord
	if err != nil || json.Unmarshal([]byte(out), &rec) != nil || rec.Outcome != lanerun.OutcomeSuccess {
		t.Fatalf("json out %q err %v", out, err)
	}
	outcome = lanerun.OutcomeGateRefused
	if _, err = runLaneRunCmd(d, args...); err == nil || !strings.Contains(err.Error(), "gate_refused") {
		t.Fatalf("an unpublishable run exited cleanly: %v", err)
	}
	// A success whose run directory could not be removed is not publishable, and
	// the exit status must say so even though the outcome alone would not.
	d.run = func(_ context.Context, deps lanerun.Deps, _ lanerun.Profile, _ lanerun.Task) (*lanerun.Result, error) {
		return &lanerun.Result{RunID: "lane-0123456789abcdef", OutboxDir: filepath.Join(deps.OutboxRoot, "x"),
			Record: lanerun.RunRecord{Outcome: lanerun.OutcomeSuccess, OutcomeClass: lanerun.ClassSuccess, Publishable: false, CleanupFailed: true}}, nil
	}
	if _, err = runLaneRunCmd(d, args...); err == nil {
		t.Fatal("a success with a failed cleanup exited zero")
	}
}

func TestLaneRunRequiresItsFlagsAndRefusesAnUnknownProfile(t *testing.T) {
	dir, task, bundle := laneRunFixture(t)
	d := explicitLaneRunDeps(t)
	d.registry = func() (*harnessregistry.Registry, error) { return laneRunSupportedRegistry(t), nil }
	if _, err := runLaneRunCmd(d, "--profile", "lane-a"); err == nil {
		t.Fatal("missing flags accepted")
	}
	_, err := runLaneRunCmd(d, "--profile", "nope", "--task-file", task, "--bundle", bundle, "--base", strings.Repeat("a", 40), "--profiles-dir", dir)
	if err == nil || !strings.Contains(err.Error(), string(lanerun.ReasonProfileUnknown)) {
		t.Fatalf("got %v", err)
	}
}

func TestLaneRunProductionGatewayFailsClosedWithoutACredentialStore(t *testing.T) {
	if _, ok := liveLaneRunDeps().gateway.(lanerun.UnwiredGateway); !ok {
		t.Fatal("the production gateway is not the fail-closed one")
	}
}

// explicitLaneRunDeps never touches the node's real directories or a gateway.
func explicitLaneRunDeps(t *testing.T) laneRunDeps {
	t.Helper()
	dir := t.TempDir()
	return laneRunDeps{
		profilesDir: func() string { return dir },
		outboxRoot:  func() string { return filepath.Join(dir, "out") },
		gateway:     lanerun.UnwiredGateway{},
		run: func(context.Context, lanerun.Deps, lanerun.Profile, lanerun.Task) (*lanerun.Result, error) {
			t.Fatal("run was reached")
			return nil, nil
		},
	}
}

func TestLaneRunReportsTheSweepOnStderrAndKeepsStdoutJSONValid(t *testing.T) {
	dir, task, bundle := laneRunFixture(t)
	reg := laneRunSupportedRegistry(t)
	report := lanerun.SweepReport{Removed: []string{filepath.Join(dir, "lane-run-1\nforged")}}
	d := laneRunDeps{
		registry:    func() (*harnessregistry.Registry, error) { return reg, nil },
		profilesDir: func() string { return dir },
		outboxRoot:  func() string { return filepath.Join(dir, "out") },
		gateway:     lanerun.UnwiredGateway{},
		run: func(_ context.Context, deps lanerun.Deps, _ lanerun.Profile, _ lanerun.Task) (*lanerun.Result, error) {
			if deps.ReportSweep != nil {
				deps.ReportSweep(report)
			}
			return &lanerun.Result{
				RunID:     "lane-0123456789abcdef",
				OutboxDir: filepath.Join(deps.OutboxRoot, "lane-0123456789abcdef"),
				Record: lanerun.RunRecord{Outcome: lanerun.OutcomeSuccess,
					OutcomeClass: lanerun.ClassOf(lanerun.OutcomeSuccess), Publishable: lanerun.Publishable(lanerun.OutcomeSuccess)},
			}, nil
		},
	}
	c := newLaneRunCommand(d)
	var stdout, stderr bytes.Buffer
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SetArgs([]string{"--profile", "lane-a", "--task-file", task, "--bundle", bundle,
		"--base", strings.Repeat("c", 40), "--json"})
	if err := c.ExecuteContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	var rec lanerun.RunRecord
	if err := json.Unmarshal(stdout.Bytes(), &rec); err != nil {
		t.Fatalf("stdout is not valid JSON: %q: %v", stdout.String(), err)
	}
	quoted := strconv.Quote(report.Removed[0])
	if !strings.Contains(stderr.String(), quoted) {
		t.Fatalf("stderr %q does not quote %q", stderr.String(), report.Removed[0])
	}
	if strings.Contains(stderr.String(), "\nforged") {
		t.Fatalf("stderr %q contains an unescaped path", stderr.String())
	}
}

func TestLaneRunGatewayURLSelectsTheForwarderAndItsIdentityCheck(t *testing.T) {
	dir, task, bundle := laneRunFixture(t)
	reg := laneRunSupportedRegistry(t)
	var got lanerun.Deps
	d := laneRunDeps{
		registry:    func() (*harnessregistry.Registry, error) { return reg, nil },
		profilesDir: func() string { return dir },
		outboxRoot:  func() string { return filepath.Join(dir, "out") },
		gateway:     lanerun.UnwiredGateway{},
		run: func(_ context.Context, deps lanerun.Deps, _ lanerun.Profile, _ lanerun.Task) (*lanerun.Result, error) {
			got = deps
			return &lanerun.Result{RunID: "lane-0123456789abcdef", OutboxDir: filepath.Join(deps.OutboxRoot, "x"),
				Record: lanerun.RunRecord{Outcome: lanerun.OutcomeSuccess, OutcomeClass: lanerun.ClassSuccess, Publishable: true}}, nil
		},
	}
	args := []string{"--profile", "lane-a", "--task-file", task, "--bundle", bundle, "--base", strings.Repeat("b", 40)}
	if _, err := runLaneRunCmd(d, args...); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Gateway.(lanerun.UnwiredGateway); !ok || got.Identity != nil {
		t.Fatalf("without --gateway-url the gateway must stay unwired: %T", got.Gateway)
	}
	// With the flag but no forwarder wiring, the command refuses.
	if _, err := runLaneRunCmd(d, append(args, "--gateway-url", "https://gateway.example.test")...); err == nil {
		t.Fatal("--gateway-url was accepted without a forwarder")
	}
	var upstream string
	marker := lanerun.ForwarderGateway{Upstream: "marker"}
	d.forwarder = func(u string) (lanerun.Gateway, lanerun.IdentityCheck) {
		upstream = u
		return marker, func(context.Context, lanerun.Profile) error { return nil }
	}
	if _, err := runLaneRunCmd(d, append(args, "--gateway-url", "https://gateway.example.test")...); err != nil {
		t.Fatal(err)
	}
	if upstream != "https://gateway.example.test" || got.Identity == nil {
		t.Fatalf("upstream %q identity %v", upstream, got.Identity)
	}
	if g, ok := got.Gateway.(lanerun.ForwarderGateway); !ok || g.Upstream != "marker" {
		t.Fatalf("gateway = %T", got.Gateway)
	}
}

// TestLiveLaneForwarderRefusesWhileTheHarnessIsTheKeyHolder pins the production
// wiring: the real forwarder gateway and the identity check on the run are both
// present, and both refuse because today the harness runs as this process's own
// user. The refusal comes before any path is inspected.
func TestLiveLaneForwarderRefusesWhileTheHarnessIsTheKeyHolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root")
	}
	forwarder := liveLaneRunDeps().forwarder
	if forwarder == nil {
		t.Fatal("no production forwarder wiring")
	}
	gw, identity := forwarder("https://gateway.example.test")
	g, ok := gw.(lanerun.ForwarderGateway)
	if !ok || g.Keys == nil || g.Identity == nil || identity == nil {
		t.Fatalf("wiring = %T identity=%v", gw, identity)
	}
	if err := g.Identity(); err == nil {
		t.Fatal("the gateway's own identity check passed for a harness that is the key holder")
	}
	if err := identity(context.Background(), lanerun.Profile{}); err == nil {
		t.Fatal("the run's identity check passed for a harness that is the key holder")
	}
	if _, err := g.Open(context.Background(), lanerun.GatewayRequest{RunID: "lane-0123456789abcdef", CredentialRef: "x", Model: "m", Wire: "anthropic_messages"}); !errors.Is(err, lanerun.ErrCredentialUnavailable) {
		t.Fatalf("Open = %v", err)
	}
}
