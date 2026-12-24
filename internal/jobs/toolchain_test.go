package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/toolchain"
)

const jobPinnedCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// jobFixturePath writes an executable tool stub and returns the directory a
// host-mode declaration prepends to its PATH.
func jobFixturePath(t *testing.T, name, output string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fixture PATH stubs use a shell script")
	}
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' '" + output + "'\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func toolchainJobDeclaration(pathPrepend []string, constraint string) declaredsession.Declaration {
	return declaredsession.Declaration{
		Name:        "fixture",
		PathPrepend: pathPrepend,
		Toolchain: &toolchain.Manifest{
			Tools: []toolchain.Tool{{Name: "fixturetool", Constraint: constraint}},
			Flake: &toolchain.Flake{Repo: "example-org/example-repo", Commit: jobPinnedCommit, Attr: "default"},
		},
	}
}

func loaderFor(declaration declaredsession.Declaration) ToolchainLoader {
	return func(_, name string) (declaredsession.Declaration, error) {
		if name != declaration.Name {
			return declaredsession.Declaration{}, declaredsession.ErrConfig
		}
		return declaration, nil
	}
}

func sessionJob(extra map[string]string) *nexus.Job {
	payload := map[string]string{toolchainSessionField: "fixture"}
	for key, value := range extra {
		payload[key] = value
	}
	return &nexus.Job{Payload: payload}
}

func TestToolchainCheckHandlerReportsSatisfiedAndDiff(t *testing.T) {
	satisfiedDir := jobFixturePath(t, "fixturetool", "fixturetool 1.4.2")
	handler := &ToolchainCheckHandler{Load: loaderFor(toolchainJobDeclaration([]string{satisfiedDir}, ">=1.4"))}
	output, err := handler.Execute(JobContext{Ctx: context.Background()}, sessionJob(nil))
	if err != nil {
		t.Fatalf("satisfied check failed: %v", err)
	}
	var parsed toolchain.Report
	if err := json.Unmarshal(output, &parsed); err != nil {
		t.Fatalf("check output is not a report: %v", err)
	}
	if !parsed.Satisfied || len(parsed.Diff()) != 0 {
		t.Fatalf("satisfied runtime reported as unsatisfied: %+v", parsed)
	}

	diffDir := jobFixturePath(t, "fixturetool", "fixturetool 0.9.1")
	handler = &ToolchainCheckHandler{Load: loaderFor(toolchainJobDeclaration([]string{diffDir}, ">=1.4"))}
	output, err = handler.Execute(JobContext{Ctx: context.Background()}, sessionJob(nil))
	if !errors.Is(err, declaredsession.ErrToolchainUnsatisfied) {
		t.Fatalf("unsatisfied check did not refuse with the typed error: %v", err)
	}
	if !strings.Contains(err.Error(), "fixturetool") {
		t.Fatalf("refusal did not carry the diff: %v", err)
	}
	var diff report
	if err := json.Unmarshal(output, &diff); err != nil {
		t.Fatalf("diff output is not a report: %v", err)
	}
	if diff.Satisfied || len(diff.Findings) != 1 || diff.Findings[0].Status != toolchain.StatusVersionMismatch {
		t.Fatalf("diff report wrong: %+v", diff)
	}
}

// report is the subset the diff assertion reads; it keeps the test independent
// of internal field names the handler already returns verbatim.
type report struct {
	Satisfied bool                `json:"satisfied"`
	Findings  []toolchain.Finding `json:"findings"`
}

func TestToolchainEnsureHandlerRefusesUnpinnedContainerAndMissingNix(t *testing.T) {
	hostPinned := toolchainJobDeclaration(nil, "*")

	unpinned := hostPinned
	unpinned.Toolchain = &toolchain.Manifest{
		Tools: hostPinned.Toolchain.Tools,
		Flake: &toolchain.Flake{Repo: "example-org/example-repo", Commit: "main"},
	}
	if _, err := (&ToolchainEnsureHandler{Load: loaderFor(unpinned)}).Execute(JobContext{Ctx: context.Background()}, sessionJob(nil)); !errors.Is(err, toolchain.ErrUnpinnedFlake) {
		t.Fatalf("unpinned flake not refused: %v", err)
	}

	noFlake := hostPinned
	noFlake.Toolchain = &toolchain.Manifest{Tools: hostPinned.Toolchain.Tools}
	if _, err := (&ToolchainEnsureHandler{Load: loaderFor(noFlake)}).Execute(JobContext{Ctx: context.Background()}, sessionJob(nil)); !errors.Is(err, toolchain.ErrUnpinnedFlake) {
		t.Fatalf("missing flake not refused: %v", err)
	}

	container := hostPinned
	container.Runtime = &declaredsession.RuntimeSpec{Kind: "container", Image: "fixture-image:1"}
	if _, err := (&ToolchainEnsureHandler{Load: loaderFor(container)}).Execute(JobContext{Ctx: context.Background()}, sessionJob(nil)); !errors.Is(err, toolchain.ErrManifest) {
		t.Fatalf("container session reached ensure: %v", err)
	}

	missingNix := &ToolchainEnsureHandler{
		Load: loaderFor(hostPinned),
		Ensure: func(ctx context.Context, request toolchain.EnsureRequest, runner toolchain.Runner, _ toolchain.NixLookup) (toolchain.Result, error) {
			return toolchain.Ensure(ctx, request, runner, func(string) (string, error) {
				return "", errors.New("not found in PATH")
			})
		},
	}
	if _, err := missingNix.Execute(JobContext{Ctx: context.Background()}, sessionJob(nil)); !errors.Is(err, toolchain.ErrNixUnavailable) {
		t.Fatalf("missing nix not refused: %v", err)
	}
}

func TestToolchainJobsReadOnlyTheSessionField(t *testing.T) {
	declaration := toolchainJobDeclaration(nil, "*")
	checks := 0
	check := func(_ context.Context, got declaredsession.Declaration) (toolchain.Report, error) {
		checks++
		if got.Name != "fixture" {
			t.Fatalf("check received %q", got.Name)
		}
		return toolchain.Report{Satisfied: true}, nil
	}
	handler := &ToolchainCheckHandler{Load: loaderFor(declaration), Check: check}
	payload := sessionJob(map[string]string{
		"command": "rm -rf /",
		"env":     "PATH=/untrusted",
		"argv":    "--danger",
	})
	if _, err := handler.Execute(JobContext{Ctx: context.Background()}, payload); err != nil {
		t.Fatalf("extra payload fields changed the check: %v", err)
	}
	if checks != 1 {
		t.Fatalf("check ran %d times", checks)
	}

	for _, job := range []*nexus.Job{
		{Payload: map[string]string{}},
		{Payload: map[string]string{toolchainSessionField: "../escape"}},
		nil,
	} {
		if _, err := handler.Execute(JobContext{Ctx: context.Background()}, job); !errors.Is(err, toolchain.ErrManifest) {
			t.Fatalf("invalid payload accepted: %v", err)
		}
	}
}

func TestToolchainJobsBoundTheProbeContext(t *testing.T) {
	handler := &ToolchainCheckHandler{
		Load: loaderFor(toolchainJobDeclaration(nil, "*")),
		Check: func(ctx context.Context, _ declaredsession.Declaration) (toolchain.Report, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Fatal("toolchain job context is unbounded")
			}
			return toolchain.Report{Satisfied: true}, nil
		},
	}
	if _, err := handler.Execute(JobContext{Ctx: context.Background()}, sessionJob(nil)); err != nil {
		t.Fatalf("bounded check failed: %v", err)
	}
}
