// Package nodeshare talks to the AceTeam node-sharing route.
//
// A node belongs to one organization. The platform can share it with other
// organizations the signed-in user belongs to. The route is addressed by the
// node's mesh (Headscale) id, accepts the user's credential, and replaces the
// whole shared-with set on every write:
//
//   - GET returns the node id, the shared organization ids, and their names.
//   - PUT takes {"shared_with_org_ids": [...]} and returns {"success": true}.
//   - A 404 on GET means the credential does not act in the owning org.
//   - A 403 on PUT means the node is an HPC allocation node and cannot be shared.
//
// This package decodes one shape per route and deliberately does not guess
// alternative payload shapes or fall back to other endpoints. The caller owns
// credential and node-id resolution.
package nodeshare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// maxErrorBody bounds how much of a server error body is retained.
	maxErrorBody = 512

	// ErrNoUserCredential is returned by callers that require a signed-in
	// user credential. A device token is intentionally never used here.
	ErrNoUserCredential = "node sharing needs a signed-in user credential (ACETEAM_API_KEY or aceteam_api_key)"
)

// APIError is a non-2xx response. It retains the status code so callers can
// distinguish an absent node from an authorization or transport failure.
type APIError struct {
	Method     string
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("node sharing API returned HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("node sharing API returned HTTP %d: %s", e.StatusCode, e.Message)
}

// IsNotFound reports whether the node was absent for this credential. The
// platform returns 404 both when the node does not exist and when the caller
// is not acting in the node's owning organization; the CLI turns that into
// one actionable message.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

// IsHPCNotShareable reports whether the platform refused the write because the
// node is an HPC allocation node, which cannot be shared.
func IsHPCNotShareable(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) &&
		apiErr.Method == http.MethodPut &&
		apiErr.StatusCode == http.StatusForbidden &&
		strings.Contains(strings.ToLower(apiErr.Message), "hpc")
}

// NotFoundMessage explains a 404 from the sharing route. The platform returns
// 404 both for a missing node and for a credential that is not acting in the
// node's owning organization, so the message names the actionable case.
func NotFoundMessage(err error) string {
	if !IsNotFound(err) {
		return err.Error()
	}
	return "node not found for this credential: the signed-in user is not acting in the owning organization"
}

// Org is one organization in a sharing response.
type Org struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Sharing is the real GET response shape.
type Sharing struct {
	NodeID           string   `json:"node_id"`
	SharedWithOrgIDs []string `json:"shared_with_org_ids"`
	SharedWithOrgs   []Org    `json:"shared_with_orgs"`
}

// Client is a typed HTTP client for the sharing route.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

// NewClient builds a client. baseURL is the API origin (for example
// https://aceteam.ai); token must be the user's credential.
func NewClient(baseURL, token string) *Client {
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		token:      token,
		httpClient: &http.Client{Timeout: 15 * time.Second},
	}
}

// Get reads the current sharing state for one node.
func (c *Client) Get(ctx context.Context, nodeID string) (*Sharing, error) {
	if err := requireNodeID(nodeID); err != nil {
		return nil, err
	}
	if c.token == "" {
		return nil, errors.New(ErrNoUserCredential)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.sharingURL(nodeID), nil)
	if err != nil {
		return nil, fmt.Errorf("build sharing request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read node sharing: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(http.MethodGet, resp.StatusCode, readBounded(resp.Body))
	}

	var out Sharing
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode node sharing: %w", err)
	}
	if out.NodeID == "" {
		out.NodeID = nodeID
	}
	return &out, nil
}

// Put replaces the whole shared-with set. The response body is not decoded:
// the contract is an HTTP status, re-read with Get to display the result.
func (c *Client) Put(ctx context.Context, nodeID string, orgIDs []string) error {
	if err := requireNodeID(nodeID); err != nil {
		return err
	}
	if c.token == "" {
		return errors.New(ErrNoUserCredential)
	}
	if orgIDs == nil {
		orgIDs = []string{}
	}
	body, err := json.Marshal(struct {
		SharedWithOrgIDs []string `json:"shared_with_org_ids"`
	}{SharedWithOrgIDs: orgIDs})
	if err != nil {
		return fmt.Errorf("encode sharing request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.sharingURL(nodeID), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build sharing request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("update node sharing: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return statusError(http.MethodPut, resp.StatusCode, readBounded(resp.Body))
	}
	return nil
}

func (c *Client) sharingURL(nodeID string) string {
	return c.baseURL + "/api/fabric/nodes/" + url.PathEscape(nodeID) + "/sharing"
}

func requireNodeID(nodeID string) error {
	if strings.TrimSpace(nodeID) == "" {
		return errors.New("node id is empty; cannot address the sharing route")
	}
	return nil
}

// statusError maps a non-2xx response. A 403 maps to the HPC explanation only
// for PUT and only when the server's error text says HPC; every other failure
// shows the server's own error text, bounded and stripped of control bytes.
func statusError(method string, status int, body []byte) error {
	message := sanitizeServerError(body)
	if method == http.MethodPut && status == http.StatusForbidden && strings.Contains(strings.ToLower(message), "hpc") {
		return &APIError{Method: method, StatusCode: status, Message: "this is an HPC allocation node and cannot be shared"}
	}
	return &APIError{Method: method, StatusCode: status, Message: message}
}

func readBounded(r io.Reader) []byte {
	body, _ := io.ReadAll(io.LimitReader(r, maxErrorBody))
	return body
}

func sanitizeServerError(body []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		payload.Error = string(body)
	}
	text := strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, payload.Error)
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > maxErrorBody {
		text = text[:maxErrorBody]
	}
	return text
}

// ValidateOrgID checks that an organization argument is a uuid. Sharing
// arguments are ids, never names: names come from the GET response.
func ValidateOrgID(id string) error {
	if _, err := uuid.Parse(strings.TrimSpace(id)); err != nil {
		return fmt.Errorf("organization id %q is not a uuid", id)
	}
	return nil
}

// Service folds the shared add/remove/re-read and id-to-name logic used by
// the CLI, TUI and enrollment. Each write is a full replacement built from
// the current GET, then re-read so callers display the server's result.
type Service struct {
	client *Client
	nodeID string
}

// NewService builds a sharing service for one node.
func NewService(client *Client, nodeID string) *Service {
	return &Service{client: client, nodeID: nodeID}
}

// NodeID returns the node id this service addresses.
func (s *Service) NodeID() string { return s.nodeID }

// List reads the current sharing state.
func (s *Service) List(ctx context.Context) (*Sharing, error) {
	return s.client.Get(ctx, s.nodeID)
}

// Add shares the node with one organization and returns the result after the
// write.
func (s *Service) Add(ctx context.Context, orgID string) (*Sharing, error) {
	if err := ValidateOrgID(orgID); err != nil {
		return nil, err
	}
	current, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	ids := appendUnique(current.SharedWithOrgIDs, strings.TrimSpace(orgID))
	if err := s.client.Put(ctx, s.nodeID, ids); err != nil {
		return nil, err
	}
	return s.List(ctx)
}

// Remove stops sharing the node with one organization and returns the result
// after the write.
func (s *Service) Remove(ctx context.Context, orgID string) (*Sharing, error) {
	if err := ValidateOrgID(orgID); err != nil {
		return nil, err
	}
	current, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(current.SharedWithOrgIDs))
	for _, id := range current.SharedWithOrgIDs {
		if id != strings.TrimSpace(orgID) {
			ids = append(ids, id)
		}
	}
	if err := s.client.Put(ctx, s.nodeID, ids); err != nil {
		return nil, err
	}
	return s.List(ctx)
}

// OrgNames maps shared organization ids to names from the same GET response.
// An id without a name is shown as the id, never invented.
func OrgNames(sharing *Sharing) []string {
	if sharing == nil {
		return nil
	}
	names := make([]string, 0, len(sharing.SharedWithOrgIDs))
	for _, id := range sharing.SharedWithOrgIDs {
		name := ""
		for _, org := range sharing.SharedWithOrgs {
			if org.ID == id {
				name = org.Name
				break
			}
		}
		if name == "" {
			name = id
		}
		names = append(names, name)
	}
	return names
}

// Organization is one entry from the user's organization list.
type Organization struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ListOrganizations reads the organizations the signed-in user belongs to.
// It uses the same user credential as the sharing route and decodes exactly
// one response shape. Callers treat any failure as "cannot offer sharing"
// rather than falling back to another endpoint.
func (c *Client) ListOrganizations(ctx context.Context) ([]Organization, error) {
	if c.token == "" {
		return nil, errors.New(ErrNoUserCredential)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/organizations", nil)
	if err != nil {
		return nil, fmt.Errorf("build organization request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list organizations: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, statusError(http.MethodGet, resp.StatusCode, readBounded(resp.Body))
	}
	var out struct {
		Organizations []Organization `json:"organizations"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("decode organizations: %w", err)
	}
	return out.Organizations, nil
}

func appendUnique(ids []string, id string) []string {
	seen := false
	out := make([]string, 0, len(ids)+1)
	for _, existing := range ids {
		if existing == id {
			seen = true
		}
		out = append(out, existing)
	}
	if !seen {
		out = append(out, id)
	}
	return out
}
