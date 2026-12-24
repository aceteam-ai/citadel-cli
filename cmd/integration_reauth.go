package cmd

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

// integrationReauthTimeout bounds one artifact fetch from the loopback bridge.
const integrationReauthTimeout = 15 * time.Second

// integrationReauthDeclarations is the declaration source for
// INTEGRATION_REAUTH_ARTIFACT. It is the same derivation the integration
// health monitor uses, so the job can only reach a bridge the heartbeat
// already reports. A seam for tests.
var integrationReauthDeclarations = integrationDeclarations

// fetchIntegrationReauth decides which bridge an INTEGRATION_REAUTH_ARTIFACT
// job reaches: only a declared integration whose kind and account_ref both
// match exactly, at its loopback base URL, with its own tenant key. The
// artifact stays in memory and is handed straight back to the handler.
func fetchIntegrationReauth(ctx context.Context, integration, accountRef string) (*worker.ReauthArtifact, error) {
	var decl *status.IntegrationDeclaration
	for _, d := range integrationReauthDeclarations() {
		if d.Integration == integration && d.AccountRef == accountRef {
			d := d
			decl = &d
			break
		}
	}
	if decl == nil {
		return nil, worker.ErrReauthUnknownIntegration
	}
	switch decl.Integration {
	case "whatsapp":
		client := &whatsapp.Client{
			BaseURL: decl.BaseURL,
			HTTP:    &http.Client{Timeout: integrationReauthTimeout, Transport: &http.Transport{Proxy: nil}},
		}
		art, err := client.ReauthArtifact(ctx, decl.APIKey)
		if errors.Is(err, whatsapp.ErrNoReauthPending) {
			return nil, worker.ErrReauthNotPending
		}
		if err != nil {
			return nil, err
		}
		return &worker.ReauthArtifact{ContentType: art.ContentType, Data: art.Data}, nil
	default:
		return nil, worker.ErrReauthUnknownIntegration
	}
}
