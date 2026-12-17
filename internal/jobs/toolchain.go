// internal/jobs/toolchain.go
//
// Node jobs for a declared session's toolchain manifest (citadel-cli#1701).
//
// TOOLCHAIN_CHECK answers with the same toolchain.Report the local
// `citadel sessions toolchain check` verb produces, and TOOLCHAIN_ENSURE runs
// the same pinned-flake materialization as `citadel sessions toolchain ensure`.
// Both jobs read exactly ONE payload field, "session": there is no free-text
// command field, no argv passthrough, and no environment override. The only
// thing either handler can execute is the pinned flake reference assembled by
// internal/toolchain, as the worker's own user.
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/declaredsession"
	"github.com/aceteam-ai/citadel-cli/internal/network"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/toolchain"
)

const (
	// toolchainSessionField is the only payload key either job reads. It names
	// a declaration in this node's sessions.yaml; the declaration is the sole
	// source of the manifest, runtime and pin.
	toolchainSessionField = "session"

	// toolchainCheckJobTimeout bounds one TOOLCHAIN_CHECK probe.
	toolchainCheckJobTimeout = 90 * time.Second
	// toolchainEnsureJobTimeout bounds one TOOLCHAIN_ENSURE materialization.
	toolchainEnsureJobTimeout = 10 * time.Minute
)

// ToolchainLoader returns one validated declaration. It is a seam for tests;
// production opens the node's own store.
type ToolchainLoader func(nodeDir, name string) (declaredsession.Declaration, error)

// ToolchainChecker is the check seam; production uses
// declaredsession.CheckToolchain.
type ToolchainChecker func(context.Context, declaredsession.Declaration) (toolchain.Report, error)

// ToolchainEnsurer is the ensure seam; production uses toolchain.Ensure.
type ToolchainEnsurer func(context.Context, toolchain.EnsureRequest, toolchain.Runner, toolchain.NixLookup) (toolchain.Result, error)

// ToolchainCheckHandler serves TOOLCHAIN_CHECK.
type ToolchainCheckHandler struct {
	// NodeDir overrides the node config directory (tests). Empty resolves
	// network.GetNodeConfigDir() at execute time.
	NodeDir string
	Load    ToolchainLoader
	Check   ToolchainChecker
}

// NewToolchainCheckHandler creates a TOOLCHAIN_CHECK handler.
func NewToolchainCheckHandler() *ToolchainCheckHandler { return &ToolchainCheckHandler{} }

// Execute reports whether the named declaration's manifest is satisfied. The
// report is the job output even when the answer is "no": a caller gets the diff
// and the typed refusal, never a bare failure.
func (h *ToolchainCheckHandler) Execute(jobCtx JobContext, job *nexus.Job) ([]byte, error) {
	name, err := toolchainSessionName(job)
	if err != nil {
		return nil, err
	}
	declaration, err := loadToolchainDeclaration(h.NodeDir, h.Load, name)
	if err != nil {
		return nil, err
	}
	check := h.Check
	if check == nil {
		check = declaredsession.CheckToolchain
	}
	ctx, cancel := context.WithTimeout(jobCtx.Context(), toolchainCheckJobTimeout)
	defer cancel()
	report, checkErr := check(ctx, declaration)
	output, marshalErr := json.Marshal(report)
	if checkErr != nil {
		if errors.Is(checkErr, declaredsession.ErrToolchainUnsatisfied) {
			return output, fmt.Errorf("%s: %w", report.Refusal(), checkErr)
		}
		return output, checkErr
	}
	return output, marshalErr
}

// ToolchainEnsureHandler serves TOOLCHAIN_ENSURE.
type ToolchainEnsureHandler struct {
	NodeDir string
	Load    ToolchainLoader
	Ensure  ToolchainEnsurer
}

// NewToolchainEnsureHandler creates a TOOLCHAIN_ENSURE handler.
func NewToolchainEnsureHandler() *ToolchainEnsureHandler { return &ToolchainEnsureHandler{} }

// Execute materializes the pinned flake for a host-mode declaration. Container
// declarations, an absent flake and an unpinned flake are refused before
// anything runs. It always builds (never installs into a profile): an install
// needs an explicit user-owned profile directory, which is a local CLI choice
// and must never arrive in a job payload.
func (h *ToolchainEnsureHandler) Execute(jobCtx JobContext, job *nexus.Job) ([]byte, error) {
	name, err := toolchainSessionName(job)
	if err != nil {
		return nil, err
	}
	declaration, err := loadToolchainDeclaration(h.NodeDir, h.Load, name)
	if err != nil {
		return nil, err
	}
	if declaration.IsContainer() {
		return nil, fmt.Errorf("%w: TOOLCHAIN_ENSURE materializes a host-mode declaration, not a container session", toolchain.ErrManifest)
	}
	if declaration.Toolchain == nil || declaration.Toolchain.Flake == nil {
		return nil, fmt.Errorf("%w: the declaration has no flake to materialize", toolchain.ErrUnpinnedFlake)
	}
	ensure := h.Ensure
	if ensure == nil {
		ensure = toolchain.Ensure
	}
	ctx, cancel := context.WithTimeout(jobCtx.Context(), toolchainEnsureJobTimeout)
	defer cancel()
	result, ensureErr := ensure(ctx, toolchain.EnsureRequest{Mode: toolchain.ModeBuild, Flake: *declaration.Toolchain.Flake}, nil, nil)
	output, marshalErr := json.Marshal(result)
	if ensureErr != nil {
		return output, ensureErr
	}
	return output, marshalErr
}

// toolchainSessionName is the whole payload contract: one declared session
// name. Every other key is ignored, so a compromised producer cannot smuggle a
// command or an environment value into either handler.
func toolchainSessionName(job *nexus.Job) (string, error) {
	if job == nil {
		return "", fmt.Errorf("%w: job payload is missing", toolchain.ErrManifest)
	}
	name := strings.TrimSpace(job.Payload[toolchainSessionField])
	if err := declaredsession.ValidateName(name); err != nil {
		return "", fmt.Errorf("%w: payload %q must be a declared session name", toolchain.ErrManifest, toolchainSessionField)
	}
	return name, nil
}

// loadToolchainDeclaration reads one declaration through the node's own store.
func loadToolchainDeclaration(nodeDir string, load ToolchainLoader, name string) (declaredsession.Declaration, error) {
	if load != nil {
		return load(nodeDir, name)
	}
	if nodeDir == "" {
		nodeDir = network.GetNodeConfigDir()
	}
	store, err := declaredsession.OpenStore(nodeDir)
	if err != nil {
		return declaredsession.Declaration{}, err
	}
	defer store.Close()
	snapshot, err := store.LoadConfig()
	if err != nil {
		return declaredsession.Declaration{}, err
	}
	declaration, ok := snapshot.Lookup(name)
	if !ok {
		return declaredsession.Declaration{}, fmt.Errorf("%w: no declaration named %q", declaredsession.ErrConfig, name)
	}
	return declaration, nil
}
