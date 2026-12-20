package redisapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
)

// CI runner broker routes (citadel-cli#1536, platform half aceteam#13241).
// The node asks for one single-use JIT runner config per slot over its
// device-authed channel; the control plane decides labels and scope from the
// node's ci-runner policy.
const (
	ciRunnerJITPath     = "/api/fabric/ci-runner/jit-config"
	ciRunnerReleasePath = "/api/fabric/ci-runner/release"
	// ciRunnerMaxResponse bounds the broker's reply. A JIT config is a few KiB.
	ciRunnerMaxResponse = 256 << 10
)

// CIRunnerMintRequest is the JIT mint request body.
type CIRunnerMintRequest struct {
	Repo       string `json:"repo"`
	Slot       string `json:"slot"`
	WorkFolder string `json:"work_folder"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
}

// CIRunnerMintResponse is the JIT mint response body. EncodedJITConfig is a
// credential: callers wrap it immediately and never log or persist it.
type CIRunnerMintResponse struct {
	RunnerID         int64    `json:"runner_id"`
	RunnerName       string   `json:"runner_name"`
	Labels           []string `json:"labels"`
	EncodedJITConfig string   `json:"encoded_jit_config"`
}

// CIRunnerReleaseRequest asks the control plane to delete an unused runner
// registration.
type CIRunnerReleaseRequest struct {
	RunnerID int64  `json:"runner_id"`
	Reason   string `json:"reason"`
}

// MintCIRunnerJIT requests one JIT runner config. It deliberately does not go
// through doRequest: that path debug-logs response bodies, and this body is a
// credential. Neither the request nor the response body is ever logged, and
// errors carry only the status and the broker's short error string.
func (c *Client) MintCIRunnerJIT(ctx context.Context, req CIRunnerMintRequest) (CIRunnerMintResponse, error) {
	var out CIRunnerMintResponse
	if req.Repo == "" || req.Slot == "" || !filepath.IsAbs(req.WorkFolder) || req.OS == "" || req.Arch == "" {
		return out, fmt.Errorf("ci-runner broker: incomplete mint request")
	}
	body, err := c.ciRunnerPost(ctx, ciRunnerJITPath, req)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return CIRunnerMintResponse{}, fmt.Errorf("ci-runner broker: malformed mint response")
	}
	if out.EncodedJITConfig == "" || out.RunnerID <= 0 || out.RunnerName == "" {
		return CIRunnerMintResponse{}, fmt.Errorf("ci-runner broker: incomplete mint response")
	}
	return out, nil
}

// ReleaseCIRunner asks the control plane to delete an idle runner
// registration the node retired. Best effort on the caller's side.
func (c *Client) ReleaseCIRunner(ctx context.Context, req CIRunnerReleaseRequest) error {
	if req.RunnerID <= 0 {
		return fmt.Errorf("ci-runner broker: invalid runner id")
	}
	switch req.Reason {
	case "retired_idle", "role_disabled", "policy_changed", "arm_failed":
	default:
		return fmt.Errorf("ci-runner broker: invalid release reason")
	}
	_, err := c.ciRunnerPost(ctx, ciRunnerReleasePath, req)
	return err
}

func (c *Client) ciRunnerPost(ctx context.Context, path string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("ci-runner broker: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ci-runner broker: request failed: %w", err)
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, ciRunnerMaxResponse+1))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ci-runner broker: status %d%s", resp.StatusCode, brokerErrorText(body))
	}
	if readErr != nil {
		return nil, fmt.Errorf("ci-runner broker: read response: %w", readErr)
	}
	if len(body) > ciRunnerMaxResponse {
		return nil, fmt.Errorf("ci-runner broker: response too large")
	}
	return body, nil
}

// brokerErrorText extracts the broker's short error string from a refusal
// body. Nothing else from the body is ever surfaced.
func brokerErrorText(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || e.Error == "" {
		return ""
	}
	msg := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, e.Error)
	if len(msg) > 200 {
		msg = msg[:200]
	}
	return ": " + msg
}
