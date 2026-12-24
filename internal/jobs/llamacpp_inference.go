// internal/jobs/llamacpp_inference.go
package jobs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/catalog"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
	"github.com/aceteam-ai/citadel-cli/internal/platform"
	"github.com/aceteam-ai/citadel-cli/services"
)

type LlamaCppInferenceHandler struct{}

// llamacppBaseURL is the host-local base URL for the llama.cpp server, using the
// citadel-owned host port (services/ports.go) rather than a hardcoded literal.
func llamacppBaseURL() string {
	return fmt.Sprintf("http://localhost:%d", services.LlamacppHostPort)
}

// NOTE (from Architect): The logic below still restarts the container for every job.
// This is a direct port of the original logic for the refactoring. The next step
// should be to modify this handler to use the llama.cpp server's API for dynamic
// model loading, eliminating the slow restart process.

func (h *LlamaCppInferenceHandler) Execute(ctx JobContext, job *nexus.Job) ([]byte, error) {
	modelFile, modelOk := job.Payload["model_file"]
	prompt, promptOk := job.Payload["prompt"]
	if !modelOk || !promptOk {
		return nil, fmt.Errorf("job payload missing 'model_file' or 'prompt' field")
	}

	// --- Step 1: Restart the llama.cpp container with the correct model ---
	ctx.Log("info", "     - [Job %s] Configuring llama.cpp to use model '%s'", job.ID, modelFile)
	homeDir := getUserHomeDir()
	composeFile := filepath.Join(homeDir, "citadel-node/services/llamacpp.yml") // Assuming standard path

	// Preflight (citadel #767 follow-up, #781): this model-swap restart execs
	// "docker" directly with no prior check. Refuse ONLY when the CLI is
	// missing (that exec would fail immediately anyway) and report a friendly
	// diagnosis instead of the raw
	// `exec: "docker": executable file not found in $PATH`-style error. A
	// daemon that failed to answer the preflight's probe is a WARNING, not a
	// refusal -- it may just be slow, and the compose-up call below already
	// surfaces docker's own error if it truly is unreachable. See
	// platform.PreflightDockerStart.
	rt := catalog.SelectContainerRuntime()
	if refuseErr, warning := platform.PreflightDockerStart(rt.EngineBin); refuseErr != nil {
		return nil, fmt.Errorf("failed to restart llama.cpp service with new model: %s", refuseErr)
	} else if warning != "" {
		ctx.Log("warn", "     - [Job %s] docker preflight: %s", job.ID, warning)
	}

	newCommand := fmt.Sprintf("--model /models/%s --host 0.0.0.0 --port 8080 --n-gpu-layers -1", modelFile)
	restartCmd := rt.ComposeCommand("-f", composeFile, "up", "-d", "--force-recreate")
	restartCmd.Env = append(os.Environ(), fmt.Sprintf("LLAMACPP_COMMAND=%s", newCommand))
	// Supply the citadel-owned host port so the compose ports line
	// (${CITADEL_LLAMACPP_BIND:-127.0.0.1}:${CITADEL_LLAMACPP_HOST_PORT}:8080)
	// resolves.
	restartCmd.Env = append(restartCmd.Env, services.HostPortEnv()...)
	// Keep the CITADEL_WORKSPACE injection contract every citadel compose path
	// follows. llamacpp's compose has no workspace bind today, but a future one
	// must not silently depend on a compose default (#1783). An unresolved
	// workspace is a hard failure (#2067); split out so the refusal is
	// unit-testable without a container runtime.
	workspaceDir, wsErr := llamacppComposeWorkspace(modelFile, homeDir)
	if wsErr != nil {
		return nil, wsErr
	}
	restartCmd.Env = append(restartCmd.Env, "CITADEL_WORKSPACE="+workspaceDir)
	// Honor an operator's aceteam-ai/citadel-cli#1023 `bind:` opt-in here too
	// (this force-recreate path does not go through ServiceHandler.serviceStart,
	// the primary bind-injection site). Best-effort: without it the compose
	// ${CITADEL_LLAMACPP_BIND:-127.0.0.1} default keeps this loopback-only, so a
	// bind unset / unreadable manifest simply falls through to loopback. The
	// manifest is the sibling of the compose file's ~/citadel-node dir.
	manifestPath := filepath.Join(homeDir, "citadel-node/citadel.yaml")
	// Bind, extra_args and model_store entries from the manifest, each
	// best-effort (see the function for the per-entry rules).
	restartCmd.Env = llamacppModelSwapManifestEnv(restartCmd.Env, manifestPath, job.ID, ctx.Log)

	if output, err := restartCmd.CombinedOutput(); err != nil {
		return output, fmt.Errorf("failed to restart llama.cpp service with new model: %w", err)
	}

	// --- Step 2: Wait for the server to become ready ---
	ctx.Log("info", "     - [Job %s] Waiting for llama.cpp server to initialize...", job.ID)
	if err := h.waitForLlamaCppReady(); err != nil {
		return nil, err
	}

	// --- Step 3: Perform the inference ---
	ctx.Log("info", "     - [Job %s] Running Llama.cpp inference", job.ID)
	return h.performInference(prompt)
}

func (h *LlamaCppInferenceHandler) waitForLlamaCppReady() error {
	llamacppURL := llamacppBaseURL() + "/completion"
	maxWait := 120 * time.Second
	pollInterval := 2 * time.Second
	startTime := time.Now()

	for time.Since(startTime) < maxWait {
		resp, httpErr := http.Post(llamacppURL, "application/json", bytes.NewBuffer([]byte("{}")))
		if httpErr != nil {
			time.Sleep(pollInterval)
			continue
		}
		if resp.StatusCode == http.StatusServiceUnavailable {
			resp.Body.Close()
			time.Sleep(pollInterval)
			continue
		}
		resp.Body.Close()
		return nil // Server is ready
	}
	return fmt.Errorf("llama.cpp server did not become ready within %v", maxWait)
}

func (h *LlamaCppInferenceHandler) performInference(prompt string) ([]byte, error) {
	requestPayload := map[string]interface{}{
		"prompt":      prompt,
		"n_predict":   256,
		"temperature": 0.7,
	}
	reqBody, _ := json.Marshal(requestPayload)
	resp, httpErr := http.Post(llamacppBaseURL()+"/completion", "application/json", bytes.NewBuffer(reqBody))
	if httpErr != nil {
		return nil, fmt.Errorf("failed to connect to llama.cpp service: %w", httpErr)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return bodyBytes, fmt.Errorf("llama.cpp API returned non-200 status: %s", resp.Status)
	}

	var responsePayload map[string]interface{}
	if json.NewDecoder(resp.Body).Decode(&responsePayload) != nil {
		return nil, fmt.Errorf("failed to parse llama.cpp response")
	}
	content, ok := responsePayload["content"].(string)
	if !ok {
		return nil, fmt.Errorf("could not find 'content' in llama.cpp response: %+v", responsePayload)
	}
	return []byte(content), nil
}

// llamacppComposeWorkspace resolves the workspace the model-swap compose up
// must inject as CITADEL_WORKSPACE: the env value when set, else the
// ~/citadel-node/workspace home default. An unresolved workspace is a hard
// failure (aceteam-ai/citadel-cli#2067): injecting nothing would let a future
// workspace bind on llamacpp.yml fall back to the compose file's :- home
// default instead of failing loudly.
func llamacppComposeWorkspace(modelFile, homeDir string) (string, error) {
	workspaceDir := os.Getenv("CITADEL_WORKSPACE")
	if workspaceDir == "" && homeDir != "" {
		workspaceDir = filepath.Join(homeDir, "citadel-node", "workspace")
	}
	if workspaceDir == "" {
		return "", fmt.Errorf("node workspace unresolved (no CITADEL_WORKSPACE and no home directory); refusing compose up for model %s (#2067)", modelFile)
	}
	return workspaceDir, nil
}

func getUserHomeDir() string {
	if sudoUser := platform.GetSudoUser(); sudoUser != "" {
		homeDir, err := platform.HomeDir(sudoUser)
		if err == nil {
			return homeDir
		}
	}
	homeDir, _ := platform.UserHomeDir()
	return homeDir
}

// llamacppModelSwapManifestEnv appends the manifest-derived env entries for the
// legacy model-swap force-recreate: the #1023 bind opt-in, the #2200 validated
// extra_args and the #2203 model_store mount for the llamacpp service.
// Best-effort: a refused extra_args/model_store list degrades to its explicit
// empty entry and is logged through log, never fails the swap. The manifest is
// the sibling of the compose file's ~/citadel-node dir. Split out so this call
// site's env contract is unit-testable without a container runtime
// (aceteam-ai/citadel-cli#2218).
func llamacppModelSwapManifestEnv(env []string, manifestPath, jobID string, log func(level, format string, args ...any)) []string {
	// Honor an operator's aceteam-ai/citadel-cli#1023 `bind:` opt-in here too
	// (this force-recreate path does not go through ServiceHandler.serviceStart,
	// the primary bind-injection site). Best-effort: without it the compose
	// ${CITADEL_LLAMACPP_BIND:-127.0.0.1} default keeps this loopback-only, so a
	// bind unset / unreadable manifest simply falls through to loopback.
	env = append(env, bindEnvForService("llamacpp", manifestServiceBindFromFile(manifestPath, "llamacpp"))...)
	// aceteam-ai/citadel-cli#2200: keep the operator's validated extra_args on
	// this force-recreate too (and pin an explicit empty value otherwise), so a
	// model swap does not silently drop them or let an ambient value through.
	// aceteam-ai/citadel-cli#2171: keep the memory cap across this
	// force-recreate (explicit empty entry otherwise).
	env, mlErr := memoryLimitComposeEnvFromManifest(env, manifestPath, "llamacpp")
	if mlErr != nil && log != nil {
		log("warn", "     - [Job %s] memory_limit ignored: %v", jobID, mlErr)
	}
	env, eaErr := extraArgsComposeEnvFromManifest(env, manifestPath, "llamacpp")
	if eaErr != nil && log != nil {
		log("warn", "     - [Job %s] extra_args ignored: %v", jobID, eaErr)
	}
	// aceteam-ai/citadel-cli#2203: keep the configured model store mounted
	// across this force-recreate (explicit empty entries otherwise).
	env, msErr := modelStoreComposeEnvFromManifest(env, manifestPath, "llamacpp")
	if msErr != nil && log != nil {
		log("warn", "     - [Job %s] model_store ignored: %v", jobID, msErr)
	}
	return env
}
