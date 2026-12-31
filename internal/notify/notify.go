// Package notify sends a notification from a Citadel node through the backend.
//
// The device token authenticates the node. The backend derives the recipient;
// the request does not contain a recipient or Telegram chat ID.
//
//	POST {api_base_url}/api/fabric/notify
//	Authorization: Bearer <device_api_token>
//	X-Fabric-Source: citadel-cli
//	Content-Type: application/json
//
// Request contract (keep in step with the backend route):
//
//   - title (string, required, non-blank)
//   - body (string, required, non-blank)
//   - target (string, optional): chat, nodes, terminal or settings
//   - conversation_id (string, optional): push deep link
//   - channel (string, optional): push or telegram; omitted means push
//   - severity (string, optional): info, warning or critical; omitted means info
//
// Optional fields are omitted from the JSON when empty, so the backend's
// defaults apply. Send refuses a channel or severity outside these sets before
// any request is made. A 2xx response means the backend accepted the handoff;
// any other status is returned as an error carrying the status and the
// backend's reason text.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platformhttp"
)

// defaultNotifyPath is the device-token notification endpoint.
const defaultNotifyPath = "/api/fabric/notify"

// fabricSourceHeader marks the request as originating from the Citadel CLI,
// matching the convention used by the remote-logs node route.
const (
	headerFabricSource = "X-Fabric-Source"
	fabricSourceValue  = "citadel-cli"
)

// Target identifies which iOS surface a notification should deep-link into.
// Values mirror the push payload target enum.
type Target string

// Channel selects the delivery path. Empty uses the backend's push default.
type Channel string

const (
	ChannelPush     Channel = "push"
	ChannelTelegram Channel = "telegram"
)

// Valid reports whether c is a channel the backend accepts. Empty is not
// valid here; callers omit the field to get the backend default.
func (c Channel) Valid() bool {
	return c == ChannelPush || c == ChannelTelegram
}

// Severity describes how urgent the notification is. Empty defaults to info.
type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityWarning  Severity = "warning"
	SeverityCritical Severity = "critical"
)

// Valid reports whether s is a severity the backend accepts. Empty is not
// valid here; callers omit the field to get the backend default.
func (s Severity) Valid() bool {
	return s == SeverityInfo || s == SeverityWarning || s == SeverityCritical
}

const (
	TargetChat     Target = "chat"
	TargetNodes    Target = "nodes"
	TargetTerminal Target = "terminal"
	TargetSettings Target = "settings"
)

// Notification is the request body sent to the backend. Org scope is carried
// by the auth token, not this struct (see package doc).
type Notification struct {
	// Title is the bold first line of the push. Required.
	Title string `json:"title"`
	// Body is the notification message. Required.
	Body string `json:"body"`
	// Target is the iOS surface to deep-link into. Optional; defaults to "chat".
	Target Target `json:"target,omitempty"`
	// ConversationID deep-links the notification to a specific chat/conversation.
	// Optional.
	ConversationID string `json:"conversation_id,omitempty"`
	// Channel and Severity are omitted to preserve the backend defaults.
	Channel  Channel  `json:"channel,omitempty"`
	Severity Severity `json:"severity,omitempty"`
}

// Result is what the caller learns about a send. Accepted means the backend
// returned a 2xx status, not that a device displayed the notification.
type Result struct {
	// Accepted is true when the backend returned a 2xx status.
	Accepted bool
	// StatusCode is the raw HTTP status returned by the backend.
	StatusCode int
}

// Client sends authenticated, org-scoped notifications to the AceTeam backend.
type Client struct {
	baseURL    string
	token      string
	path       string
	httpClient *http.Client
}

// Config configures a notify Client.
type Config struct {
	// BaseURL is the AceTeam API base URL (e.g. "https://aceteam.ai").
	// Typically deviceConfig.APIBaseURL, falling back to the auth-service URL.
	BaseURL string
	// Token is the device_api_token from device authentication. Required.
	Token string
	// Path overrides the notify endpoint path (defaults to defaultNotifyPath).
	// Useful when routing requests through another compatible endpoint.
	Path string
	// HTTPClient overrides the HTTP client (mainly for tests). Optional.
	HTTPClient *http.Client
}

// NewClient builds a notify Client from cfg.
func NewClient(cfg Config) *Client {
	path := cfg.Path
	if path == "" {
		path = defaultNotifyPath
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second, Transport: platformhttp.New(cfg.BaseURL, platformhttp.Options{})}
	}
	return &Client{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		token:      cfg.Token,
		path:       path,
		httpClient: hc,
	}
}

// Send delivers a notification to the org via the backend. It returns a Result
// describing whether the backend accepted the notification (a 2xx). A nil
// error with Result.Accepted == true means the backend completed its handoff;
// the node cannot observe whether a device displayed the notification.
func (c *Client) Send(ctx context.Context, n Notification) (*Result, error) {
	if c.token == "" {
		return nil, fmt.Errorf("notify: missing device API token (run 'citadel init' or 'citadel login')")
	}
	if c.baseURL == "" {
		return nil, fmt.Errorf("notify: missing API base URL")
	}
	if strings.TrimSpace(n.Title) == "" {
		return nil, fmt.Errorf("notify: title is required")
	}
	if strings.TrimSpace(n.Body) == "" {
		return nil, fmt.Errorf("notify: body is required")
	}
	if n.Channel != "" && !n.Channel.Valid() {
		return nil, fmt.Errorf("notify: channel must be push or telegram")
	}
	if n.Severity != "" && !n.Severity.Valid() {
		return nil, fmt.Errorf("notify: severity must be info, warning, or critical")
	}

	payload, err := json.Marshal(n)
	if err != nil {
		return nil, fmt.Errorf("notify: marshal request: %w", err)
	}

	url := c.baseURL + c.path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("notify: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set(headerFabricSource, fabricSourceValue)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("notify: send request: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return &Result{Accepted: true, StatusCode: resp.StatusCode}, nil
	}

	return &Result{Accepted: false, StatusCode: resp.StatusCode},
		fmt.Errorf("notify: delivery was not accepted (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
}
