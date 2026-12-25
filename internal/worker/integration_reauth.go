// internal/worker/integration_reauth.go
//
// INTEGRATION_REAUTH_ARTIFACT job handler (integration-hosts H6b). When a
// bridge on this node needs a human to re-authenticate (the heartbeat's
// integration block reports needs_human), the platform asks the node for the
// pending artifact, today the WhatsApp pairing QR as an image. The node fetches
// it from the loopback bridge's GET /integration/reauth and returns it in the
// job result, held only in memory.
//
// # Return contract
//
// The output map, like FILE_READ_BYTES, marks the encoding explicitly:
//
//	{
//	  "integration":  "whatsapp",
//	  "account_ref":  "<opaque ref>",
//	  "pending":      true,
//	  "content_type": "image/png",   // present only when pending
//	  "encoding":     "base64",      // present only when pending
//	  "content":      "<base64>",    // present only when pending
//	  "size_bytes":   1234            // present only when pending
//	}
//
// A bridge 404 (nothing pending) is a SUCCESS with "pending": false, so the
// platform can tell "already signed in" from a failure.
//
// # Leak discipline
//
// The artifact bytes, and anything derived from them, appear only in the
// "content" field of the result. No log line or error string in this file is
// built from them, and nothing here touches the filesystem.
// integration_reauth_test.go's sentinel test pins both.
//
// # Privilege gating
//
// The artifact lets whoever holds it take over the account, so the job is
// honored ONLY on this node's per-node stream, like WHATSAPP_PROVISION.
package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
)

// ErrReauthNotPending is returned by IntegrationReauthConfig.Fetch when the
// bridge has no artifact pending (its 404).
var ErrReauthNotPending = errors.New("no reauth artifact pending")

// ErrReauthUnknownIntegration is returned by Fetch when no declared integration
// on this node matches the requested integration and account_ref.
var ErrReauthUnknownIntegration = errors.New("no such integration on this node")

// ReauthArtifact is the fetched artifact. Data must never be logged or stored.
type ReauthArtifact struct {
	ContentType string
	Data        []byte
}

// IntegrationReauthConfig configures an IntegrationReauthHandler.
type IntegrationReauthConfig struct {
	// Fetch resolves the declared integration and fetches its pending
	// artifact from the loopback bridge. It returns ErrReauthNotPending for a
	// bridge 404 and ErrReauthUnknownIntegration when nothing matches. Its
	// error text must never contain artifact bytes. Wired in cmd.
	Fetch func(ctx context.Context, integration, accountRef string) (*ReauthArtifact, error)
	// Log receives operational lines only (integration, account_ref, outcome).
	Log func(format string, args ...any)
}

// IntegrationReauthHandler processes INTEGRATION_REAUTH_ARTIFACT jobs.
type IntegrationReauthHandler struct {
	cfg IntegrationReauthConfig
}

// NewIntegrationReauthHandler constructs the handler.
func NewIntegrationReauthHandler(cfg IntegrationReauthConfig) *IntegrationReauthHandler {
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	return &IntegrationReauthHandler{cfg: cfg}
}

// CanHandle reports whether this handler processes the given job type.
func (h *IntegrationReauthHandler) CanHandle(jobType string) bool {
	return jobType == JobTypeIntegrationReauthArtifact
}

// reauthFieldMaxLen matches the account_ref cap the integration heartbeat
// applies, so any ref the platform saw there is accepted here.
const reauthFieldMaxLen = 64

// validReauthField reports whether s is a non-empty opaque token of letters,
// digits, '.', '_', '+' and '-' (the integration heartbeat's character set).
// A value outside it is refused rather than cleaned, so the handler never
// fetches for an integration the platform did not name exactly.
func validReauthField(s string) bool {
	if s == "" || len(s) > reauthFieldMaxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '+' || c == '-') {
			return false
		}
	}
	return true
}

// Execute fetches the pending reauth artifact. See the file doc for the
// contract, the privilege gate and the leak discipline.
func (h *IntegrationReauthHandler) Execute(ctx context.Context, job *Job, stream StreamWriter) (*JobResult, error) {
	if !isPerNodeStream(job.SourceQueue) {
		return reauthFailure(fmt.Errorf(
			"INTEGRATION_REAUTH_ARTIFACT refused: must be dispatched to the per-node stream")), nil
	}
	if h.cfg.Fetch == nil {
		return reauthFailure(fmt.Errorf("INTEGRATION_REAUTH_ARTIFACT handler is misconfigured: no fetch function")), nil
	}
	integration := payloadString(job.Payload, "integration")
	accountRef := payloadString(job.Payload, "account_ref")
	if !validReauthField(integration) {
		return reauthFailure(fmt.Errorf("INTEGRATION_REAUTH_ARTIFACT: missing or invalid integration")), nil
	}
	if !validReauthField(accountRef) {
		return reauthFailure(fmt.Errorf("INTEGRATION_REAUTH_ARTIFACT: missing or invalid account_ref")), nil
	}

	art, err := h.cfg.Fetch(ctx, integration, accountRef)
	out := map[string]any{"integration": integration, "account_ref": accountRef}
	switch {
	case errors.Is(err, ErrReauthNotPending):
		h.cfg.Log("INTEGRATION_REAUTH_ARTIFACT: integration=%s account_ref=%s pending=false", integration, accountRef)
		out["pending"] = false
		return &JobResult{Status: JobStatusSuccess, Output: out}, nil
	case err != nil:
		h.cfg.Log("INTEGRATION_REAUTH_ARTIFACT: integration=%s account_ref=%s failed: %v", integration, accountRef, err)
		return reauthFailure(fmt.Errorf("INTEGRATION_REAUTH_ARTIFACT failed: %w", err)), nil
	case art == nil || len(art.Data) == 0 || art.ContentType == "":
		return reauthFailure(fmt.Errorf("INTEGRATION_REAUTH_ARTIFACT failed: bridge returned no artifact")), nil
	}

	h.cfg.Log("INTEGRATION_REAUTH_ARTIFACT: integration=%s account_ref=%s pending=true size_bytes=%d",
		integration, accountRef, len(art.Data))
	out["pending"] = true
	out["content_type"] = art.ContentType
	out["encoding"] = "base64"
	out["content"] = base64.StdEncoding.EncodeToString(art.Data)
	out["size_bytes"] = len(art.Data)
	return &JobResult{Status: JobStatusSuccess, Output: out}, nil
}

func reauthFailure(err error) *JobResult {
	return &JobResult{Status: JobStatusFailure, Error: err, Output: map[string]any{"error": err.Error()}}
}

// Ensure IntegrationReauthHandler implements JobHandler.
var _ JobHandler = (*IntegrationReauthHandler)(nil)
