package ghtoken

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultGitHubAPI is the public GitHub REST API base.
const DefaultGitHubAPI = "https://api.github.com"

// GitHubRevoker invalidates an installation token with
// DELETE /installation/token, authenticated by the token itself.
type GitHubRevoker struct {
	base   *url.URL
	client *http.Client
}

// NewGitHubRevoker builds a revoker for baseURL (empty means
// DefaultGitHubAPI). It refuses a non-https base unless the host is a
// loopback address, and never follows redirects, so the token is sent only
// to the configured host. client may be nil.
func NewGitHubRevoker(baseURL string, client *http.Client) (*GitHubRevoker, error) {
	if baseURL == "" {
		baseURL = DefaultGitHubAPI
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("ghtoken: invalid GitHub API base URL")
	}
	switch u.Scheme {
	case "https":
	case "http":
		ip := net.ParseIP(u.Hostname())
		if ip == nil || !ip.IsLoopback() {
			return nil, errors.New("ghtoken: GitHub API base must be https")
		}
	default:
		return nil, errors.New("ghtoken: GitHub API base must be https")
	}
	c := &http.Client{Timeout: 15 * time.Second}
	if client != nil {
		cp := *client
		c = &cp
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &GitHubRevoker{base: u, client: c}, nil
}

// Revoke invalidates token. A 204 is success; a 401 means GitHub no longer
// accepts the token (expired or already revoked), which is also success.
// Errors never include the token or the response body.
func (r *GitHubRevoker) Revoke(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	endpoint := *r.base
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/installation/token"
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint.String(), nil)
	if err != nil {
		return errors.New("ghtoken: build revoke request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := r.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("ghtoken: revoke request: %w", ctx.Err())
		}
		return errors.New("ghtoken: revoke request failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusUnauthorized:
		return nil
	default:
		return fmt.Errorf("ghtoken: revoke returned HTTP %d", resp.StatusCode)
	}
}
