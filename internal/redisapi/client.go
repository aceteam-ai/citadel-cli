package redisapi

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
	"sync"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/deliverymetadata"
	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/platformhttp"
	"github.com/aceteam-ai/citadel-cli/internal/redact"
	"github.com/google/uuid"
)

// Client provides HTTP-based access to the AceTeam Redis API proxy.
type Client struct {
	consumeProtocols sync.Map
	baseURL          string
	token            string
	httpClient       *http.Client
	workerID         string

	// wsClient is the WebSocket client for real-time pub/sub. It is built once
	// in NewClient and NEVER reassigned or nil'd afterwards.
	//
	// It used to be created lazily by EnableWebSocket and set back to nil when
	// the connect failed, which is what made a single failed connect permanent:
	// with no object left there was nothing to retry (issue #723). Owning it for
	// the Client's whole life means EnableWebSocket is a safe, idempotent
	// "connect if not connected" that a background retry loop can call, and the
	// field is immutable so readers (Publish) need no lock.
	//
	// Connected-ness, not existence, is the gate everywhere: a non-nil wsClient
	// that has never dialed reports IsConnected()==false and Publish falls back
	// to HTTP exactly as before.
	wsClient *WSClient

	// closed is set by Close so a retry loop that is still in flight cannot
	// resurrect the WebSocket after shutdown has begun.
	closed atomic.Bool

	// Debug callback (optional)
	debugFunc func(format string, args ...any)

	// Node identity metadata injected into stream events
	nodeMeta *NodeMeta

	// lastConsumeStatus is the HTTP status code of the most recent
	// jobs/consume request. Exposed via LastConsumeStatus() so the worker
	// introspection path can report it (issue #236). The pre-fix #3924 bug
	// surfaced here as repeated 400s with no visible error in the log file.
	lastConsumeStatus int32

	// rateLimitedSince / rateLimitRetryAfter track an open platform 429
	// window (citadel-cli#1677): the first 429 of the streak and the latest
	// server-requested wait. Any later 2xx clears both. Shared by every route on
	// this client, which matches the platform's single per-node bucket.
	//
	// The pair is advisory status, but readers (RateLimitWindow) must never see
	// the first field updated and the second still stale while a concurrent
	// success or limit response lands. One mutex covers the whole update/read
	// instead of two independent atomics (citadel-cli#1690).
	rateLimitMu         sync.Mutex
	rateLimitedSince    time.Time
	rateLimitRetryAfter time.Duration
}

// ClientConfig holds configuration for the API client.
type ClientConfig struct {
	// BaseURL is the AceTeam API base URL (e.g., "https://aceteam.ai")
	BaseURL string

	// Token is the device_api_token from device authentication
	Token string

	// Timeout is the HTTP request timeout (default: 30s)
	Timeout time.Duration

	// DebugFunc is an optional callback for debug logging
	DebugFunc        func(format string, args ...any)
	PlatformObserver platformhttp.Observer

	// WebSocketProxy is passed to the WebSocket client as its dial proxy. nil
	// (every ordinary node) dials directly. The REST transport already honors
	// HTTPS_PROXY through the cloned default transport.
	WebSocketProxy func(*http.Request) (*url.URL, error)
}

// NewClient creates a new Redis API client.
func NewClient(cfg ClientConfig) *Client {
	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Second
	}

	c := &Client{
		baseURL: cfg.BaseURL,
		token:   cfg.Token,
		httpClient: &http.Client{
			Timeout:   cfg.Timeout,
			Transport: platformhttp.New(cfg.BaseURL, platformhttp.Options{Debugf: cfg.DebugFunc, Observe: cfg.PlatformObserver}),
		},
		workerID:  fmt.Sprintf("citadel-%s", uuid.New().String()[:8]),
		debugFunc: cfg.DebugFunc,
	}

	// Build the WebSocket client up front (it does not dial until Connect).
	// See the wsClient field comment: owning it for the Client's lifetime is
	// what makes a failed connect retryable instead of terminal (issue #723).
	c.wsClient = NewWSClient(WSClientConfig{
		BaseURL:          cfg.BaseURL,
		Token:            cfg.Token,
		ReconnectEnabled: true,
		DebugFunc:        cfg.DebugFunc,
		Proxy:            cfg.WebSocketProxy,
	})

	return c
}

// debug logs a message if debug function is configured
func (c *Client) debug(format string, args ...any) {
	if c.debugFunc != nil {
		c.debugFunc(format, args...)
	}
}

// BaseURL returns the API base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

func (c *Client) RedialPlatformConnections() { platformhttp.RedialClient(c.httpClient) }

// WorkerID returns the unique worker identifier.
func (c *Client) WorkerID() string {
	return c.workerID
}

// LastConsumeStatus returns the HTTP status code of the most recent
// jobs/consume request, or 0 if no consume request has been made yet.
// Used by the worker introspection path (issue #236) to report whether the
// consume loop is succeeding (200) or being rejected (e.g. 400/401/403).
func (c *Client) LastConsumeStatus() int {
	return int(atomic.LoadInt32(&c.lastConsumeStatus))
}

// RateLimitWindow reports an open platform 429 window: when the first 429 of the
// streak arrived and the latest Retry-After. ok is false once any request has
// succeeded since (or if none was ever limited).
func (c *Client) RateLimitWindow() (since time.Time, retryAfter time.Duration, ok bool) {
	c.rateLimitMu.Lock()
	defer c.rateLimitMu.Unlock()
	if c.rateLimitedSince.IsZero() {
		return time.Time{}, 0, false
	}
	return c.rateLimitedSince, c.rateLimitRetryAfter, true
}

func (c *Client) noteRateLimited(retryAfter time.Duration) {
	c.rateLimitMu.Lock()
	defer c.rateLimitMu.Unlock()
	if c.rateLimitedSince.IsZero() {
		c.rateLimitedSince = time.Now()
	}
	c.rateLimitRetryAfter = retryAfter
}

func (c *Client) clearRateLimited() {
	c.rateLimitMu.Lock()
	defer c.rateLimitMu.Unlock()
	c.rateLimitedSince = time.Time{}
	c.rateLimitRetryAfter = 0
}

// Ping verifies the API connection by making a simple request.
func (c *Client) Ping(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/api/fabric/redis/ping", nil)
	if err != nil {
		return fmt.Errorf("failed to create ping request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("ping failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		// Refusal bodies can echo credentials. Do not read or retain them.
		return newAuthorizationError(resp.StatusCode, http.MethodGet, "/api/fabric/redis/ping")
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		// A 429 carries a structured rate-limit hint (retry_after/reset_at).
		// Return it as a typed error so the connect-retry loop can honor the
		// server's backoff instead of hammering into the daily quota (#443).
		// Its body can be arbitrarily large, so quote and retain only the
		// bounded text the other non-consume routes use (#1690, #2369).
		if resp.StatusCode == http.StatusTooManyRequests {
			diagnostic := truncateBody(body)
			c.debug("response: %d - %s", resp.StatusCode, diagnostic)
			rle := boundedRateLimitError(resp.StatusCode, body, resp.Header)
			rle.Body = diagnostic
			return rle
		}
		return fmt.Errorf("ping failed with status %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

// Close closes the HTTP client and WebSocket if connected.
func (c *Client) Close() error {
	c.closed.Store(true)
	if c.httpClient != nil {
		c.httpClient.CloseIdleConnections()
	}
	if c.wsClient != nil {
		return c.wsClient.Close()
	}
	return nil
}

// ErrClientClosed is returned by EnableWebSocket once Close has run, so a
// background retry loop that outlives shutdown cannot re-dial a closed client.
var ErrClientClosed = errors.New("redis API client is closed")

// EnableWebSocket connects the WebSocket client for real-time pub/sub.
// This allows Publish calls to use WebSocket instead of HTTP when connected.
//
// It is idempotent and safe to call repeatedly: when already connected it is a
// no-op, and when not connected it makes exactly one dial attempt and reports
// the outcome. That is deliberate -- the caller owns the retry policy (see
// cmd/work.go's enableWebSocketWithRetry, issue #723) so a failed connect backs
// off instead of hot-looping and never leaves the client permanently HTTP-only.
//
// On failure the WebSocket client is retained (not nil'd), so the very next
// call can succeed.
func (c *Client) EnableWebSocket(ctx context.Context) error {
	if c.closed.Load() {
		return ErrClientClosed
	}
	if c.wsClient == nil {
		return fmt.Errorf("WebSocket client not initialized")
	}
	if c.wsClient.IsConnected() {
		return nil
	}

	if err := c.wsClient.Connect(ctx); err != nil {
		return fmt.Errorf("failed to connect WebSocket: %w", err)
	}

	c.debug("WebSocket enabled for real-time pub/sub")
	return nil
}

// Pub/sub transport names reported by PubSubTransport.
const (
	PubSubTransportWebSocket = "websocket"
	PubSubTransportHTTP      = "http"
)

// PubSubTransport reports which transport Publish will currently use:
// "websocket" when the real-time connection is up, "http" when it is not and
// publishes fall back to the REST route.
//
// This exists so the degraded state is visible without a debugger: a node whose
// startup WebSocket connect failed used to be indistinguishable from a healthy
// one at default log level (issue #723). Surfaced through the worker liveness
// payload and `citadel status`.
func (c *Client) PubSubTransport() string {
	if c.IsWebSocketConnected() {
		return PubSubTransportWebSocket
	}
	return PubSubTransportHTTP
}

// WebSocket returns the WebSocket client if enabled, nil otherwise.
func (c *Client) WebSocket() *WSClient {
	return c.wsClient
}

// IsWebSocketConnected returns whether the WebSocket is currently connected.
func (c *Client) IsWebSocketConnected() bool {
	return c.wsClient != nil && c.wsClient.IsConnected()
}

// SetNodeMeta sets the node identity metadata that will be included in all stream events.
func (c *Client) SetNodeMeta(nodeID, nodeName string) {
	c.nodeMeta = &NodeMeta{NodeID: nodeID, NodeName: nodeName}
}

// FetchWorkerConfig retrieves worker configuration from the AceTeam API.
// Returns queue name, consumer group, and org ID for the authenticated device.
// If the endpoint returns 404 (not yet deployed), returns nil without error
// so callers can fall back to defaults.
func (c *Client) FetchWorkerConfig(ctx context.Context) (*WorkerConfigResponse, error) {
	var resp WorkerConfigResponse
	err := c.doRequest(ctx, "GET", "/api/fabric/worker-config", nil, &resp)
	if err != nil {
		// Treat 404 as "endpoint not deployed yet" — return nil so the caller
		// falls back to hardcoded defaults rather than failing.
		if errStr := err.Error(); len(errStr) > 0 {
			// Check for 404 in the error message (API error format)
			if contains404(errStr) {
				c.debug("worker-config endpoint not available (404), using defaults")
				return nil, nil
			}
		}
		return nil, fmt.Errorf("failed to fetch worker config: %w", err)
	}

	return &resp, nil
}

// contains404 checks if an error string indicates an HTTP 404 response.
func contains404(s string) bool {
	return len(s) > 0 && (strings.Contains(s, "status 404") || strings.Contains(s, "\"404\""))
}

// doRequest performs an HTTP request with authentication and JSON handling.
func (c *Client) doRequest(ctx context.Context, method, path string, body any, result any) error {
	return c.doRequestWithClient(c.httpClient, ctx, method, path, body, result)
}

func (c *Client) doRequestWithClient(client *http.Client, ctx context.Context, method, path string, body any, result any) error {
	var reqBody io.Reader
	if body != nil {
		jsonData, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("failed to marshal request body: %w", err)
		}
		reqBody = bytes.NewReader(jsonData)
		// Request data and query values may contain credentials or job payloads.
		// Emit the same closed diagnostic labels used by authorization errors.
		c.debug("request: %s %s - body omitted", authorizationMethod(method), authorizationPath(path))
	} else {
		c.debug("request: %s %s", authorizationMethod(method), authorizationPath(path))
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reqBody)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		if path == "/api/fabric/redis/jobs/consume" {
			return jobprivacy.DeliveryErrorContext(method+" "+path+" request failed", err)
		}
		return fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	// Keep consume status provenance even when authorization refuses before
	// reading the body. This is the HTTP answer, not inferred linkage state.
	if strings.Contains(path, "/jobs/consume") {
		atomic.StoreInt32(&c.lastConsumeStatus, int32(resp.StatusCode))
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		c.debug("response: %d - <authorization refusal body omitted> token=%s", resp.StatusCode, redact.Fingerprint(c.token))
		return newAuthorizationError(resp.StatusCode, method, path)
	}

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		if path == "/api/fabric/redis/jobs/consume" {
			prefix := fmt.Sprintf("%s %s returned status %d while reading job delivery body", method, path, resp.StatusCode)
			return jobprivacy.DeliveryErrorContext(prefix, err)
		}
		return fmt.Errorf("failed to read response body: %w", err)
	}

	// This exact authenticated route response negotiates the registered queue
	// protocol before any delivery is read. Never match a generic 409 or echo body.
	if path == "/api/fabric/redis/jobs/consume" && resp.StatusCode == http.StatusConflict && len(respBody) <= durableControlReplyLimit {
		if object, parseErr := closedControlObject(respBody, "error"); parseErr == nil {
			var reason string
			if json.Unmarshal(object["error"], &reason) == nil && reason == "Queue protocol mismatch" {
				return errQueueProtocolMismatch
			}
		}
	}

	// Consume bodies can carry in-flight job credentials, including malformed
	// deliveries. Keep the decoder's original bytes but omit bodies from ALL
	// consume diagnostics, including errors before a handler can redact them.
	diagnosticBody := respBody
	if path == "/api/fabric/redis/jobs/consume" {
		diagnosticBody = []byte("<job delivery body omitted>")
	} else if resp.StatusCode == http.StatusTooManyRequests {
		// A proxy 429 body can be arbitrarily large and its `error` text is
		// quoted into the typed Message and the debug log. Bound both to the
		// same limit as every other error body (citadel-cli#1690).
		diagnosticBody = []byte(truncateBody(diagnosticBody))
	}
	c.debug("response: %d - %s", resp.StatusCode, string(diagnosticBody))

	// Handle error responses.
	//
	// Non-authorization errors carry method, path, HTTP status and the (truncated)
	// response body, because the callers of this package deliberately no longer
	// second-guess a 2xx (see pubsub.go): this error string is the ONLY record of
	// why a call failed. Issue #721 was slow to diagnose precisely because the
	// old strings dropped the status and the path.
	//
	// The literal "status %d" substring is load-bearing: contains404 greps for it
	// so FetchWorkerConfig can fall back to defaults on a 404. Keep it verbatim.
	if resp.StatusCode == http.StatusTooManyRequests {
		// Typed so callers (heartbeat, consume loop) can honor the server's
		// backoff instead of retrying at their normal cadence (#1677). The body
		// hint wins; the Retry-After header covers an edge proxy's bodyless 429.
		// Parse timing hints from the real bytes, but retain no response text
		// from consume: even an error envelope can echo job credentials.
		rle := boundedRateLimitError(resp.StatusCode, respBody, resp.Header)
		rle.Body = string(diagnosticBody)
		if path == "/api/fabric/redis/jobs/consume" {
			rle.Message = "rate limit exceeded"
			rle.Window = ""
		}
		c.noteRateLimited(rle.Wait(time.Now()))
		return rle
	}
	if resp.StatusCode >= 400 {
		var apiErr APIError
		if err := json.Unmarshal(diagnosticBody, &apiErr); err == nil && apiErr.Error != "" {
			apiErr.StatusCode = resp.StatusCode
			return fmt.Errorf("%s %s failed with status %d: API error: %s", method, path, resp.StatusCode, apiErr.Err())
		}
		return fmt.Errorf("%s %s failed with status %d: %s", method, path, resp.StatusCode, truncateBody(diagnosticBody))
	}

	c.clearRateLimited()

	// Parse success response
	if result != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, result); err != nil {
			if path == "/api/fabric/redis/jobs/consume" {
				prefix := fmt.Sprintf("%s %s returned status %d with an unparseable job delivery body", method, path, resp.StatusCode)
				return jobprivacy.DeliveryErrorContext(prefix, err)
			}
			return fmt.Errorf("%s %s returned status %d with an unparseable body (%s): %w",
				method, path, resp.StatusCode, truncateBody(diagnosticBody), err)
		}
		// Capture after the unchanged decoder. Diagnostic omission above never
		// substitutes or changes the original bytes used by passive observations.
		if method == http.MethodPost && path == "/api/fabric/redis/jobs/consume" {
			if consume, ok := result.(*ConsumeResponse); ok && len(consume.Messages) > 0 {
				consume.Messages[0].Data.observation = deliverymetadata.CaptureHTTP(respBody)
			}
		}
	}

	return nil
}

// maxErrorBodyBytes bounds how much of a response body is quoted into an error
// string. Enough to carry a JSON error payload, small enough that a stray HTML
// error page does not flood the log.
const maxErrorBodyBytes = 512

// boundedRateLimitError builds the typed 429 error shared by the routes in this
// package. The real body is parsed so numeric/time hints survive, but the quoted
// human-readable Message is bounded like any other error body (citadel-cli#1690).
// The caller sets Body to its own bounded or omitted text. The Retry-After
// header is the fallback for an edge proxy's bodyless 429.
func boundedRateLimitError(statusCode int, body []byte, header http.Header) *RateLimitError {
	rle := parseRateLimitError(statusCode, string(body))
	rle.Message = truncateBody([]byte(rle.Message))
	if rle.RetryAfter <= 0 && rle.ResetAt.IsZero() {
		if d, ok := parseRetryAfterHeader(header.Get("Retry-After"), time.Now()); ok {
			rle.RetryAfter = d
		}
	}
	return rle
}

// truncateBody renders a response body for inclusion in an error message.
func truncateBody(body []byte) string {
	if len(body) == 0 {
		return "<empty body>"
	}
	if len(body) > maxErrorBodyBytes {
		return string(body[:maxErrorBodyBytes]) + fmt.Sprintf("... (%d bytes total)", len(body))
	}
	return string(body)
}
