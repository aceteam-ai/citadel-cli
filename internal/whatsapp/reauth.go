package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
)

// ReauthPath is the bridge route that serves the pending re-authentication
// artifact (the pairing QR as an image) for a tenant.
const ReauthPath = "/integration/reauth"

// MaxReauthArtifactBytes caps the artifact read from the bridge. A pairing QR
// image is a few kilobytes; anything larger is refused, never truncated.
const MaxReauthArtifactBytes = 1 << 20

// ErrNoReauthPending means the bridge answered 404: no QR is pending, so there
// is nothing for a human to scan.
var ErrNoReauthPending = errors.New("no reauth artifact pending")

// ReauthArtifact is the pending artifact as the bridge served it. Data holds
// the raw image bytes; callers must never log or persist it.
type ReauthArtifact struct {
	ContentType string
	Data        []byte
}

// ReauthArtifact fetches GET /integration/reauth with the tenant's data-plane
// key (the same X-API-Key auth as /health and /qr.txt). It owns what the node
// accepts from the bridge: 200 with an image content type and a non-empty body
// within MaxReauthArtifactBytes, or 404 as ErrNoReauthPending. Redirects are
// never followed. Errors carry status codes and structural facts only, never
// body bytes, because the body is the artifact itself.
func (c *Client) ReauthArtifact(ctx context.Context, apiKey string) (*ReauthArtifact, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+ReauthPath, nil)
	if err != nil {
		return nil, fmt.Errorf("reauth request: invalid bridge address")
	}
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	req.Header.Set("Cache-Control", "no-store")

	base := c.HTTP
	if base == nil {
		base = &http.Client{Timeout: httpTimeout}
	}
	hc := *base
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("reauth fetch: %w", ctx.Err())
		}
		return nil, fmt.Errorf("reauth fetch: bridge unreachable")
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, ErrNoReauthPending
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("reauth fetch refused (HTTP %d)", resp.StatusCode)
	default:
		return nil, fmt.Errorf("reauth fetch failed (HTTP %d)", resp.StatusCode)
	}

	ct, ok := reauthImageType(resp.Header.Get("Content-Type"))
	if !ok {
		return nil, fmt.Errorf("reauth fetch: bridge returned a non-image content type")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxReauthArtifactBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reauth fetch: body read failed")
	}
	if len(data) > MaxReauthArtifactBytes {
		return nil, fmt.Errorf("reauth fetch: artifact exceeds %d bytes", MaxReauthArtifactBytes)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("reauth fetch: empty artifact")
	}
	return &ReauthArtifact{ContentType: ct, Data: data}, nil
}

// reauthImageTypes is the closed set of media types passed back to the
// platform. Anything else (HTML error pages, JSON, SVG with script) is refused.
var reauthImageTypes = map[string]struct{}{
	"image/png":  {},
	"image/jpeg": {},
	"image/webp": {},
}

func reauthImageType(header string) (string, bool) {
	mt, _, err := mime.ParseMediaType(header)
	if err != nil {
		return "", false
	}
	mt = strings.ToLower(mt)
	_, ok := reauthImageTypes[mt]
	return mt, ok
}
