package lanesession

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Limits.
const (
	defaultCallTimeout  = 15 * time.Second
	defaultMaxResponse  = 1 << 20
	mcpProtocolVersion  = "2025-06-18"
	maxHeartbeatReason  = 200
	inboxDrainMetaKey   = "ai.aceteam/inbox"
	defaultServerName   = "aceteam"
	maxInboxBatch       = 50
	maxMessageIDBytes   = 128
	maxSenderBytes      = 128
	maxMessageBodyBytes = 64 << 10
)

// HTTPConfig configures Client.
type HTTPConfig struct {
	// BaseURL is the platform origin, https (or http to a loopback host).
	BaseURL string
	// Server is the MCP server name; empty means "aceteam".
	Server string
	// Credentials supplies the lane bearer. Required.
	Credentials CredentialProvider
	// HTTP is the transport; nil means a default client. Its redirects are
	// always refused and its timeout is set.
	HTTP *http.Client
	// CallTimeout bounds each HTTP call; zero means 15s.
	CallTimeout time.Duration
	// MaxResponseBytes bounds each response body; zero means 1 MiB.
	MaxResponseBytes int64
	// OnAnomaly is told when the platform appended content to a tool result
	// that this client did not ask for (for example a drained inbox message).
	// kind is a short fixed word.
	OnAnomaly func(kind string)
}

// Client is the HTTP Platform. It is safe for concurrent use.
type Client struct {
	origin   string
	endpoint string
	creds    CredentialProvider
	hc       *http.Client
	timeout  time.Duration
	maxResp  int64
	anomaly  func(string)

	mu      sync.Mutex
	session string // Mcp-Session-Id
	lane    string // the lane the MCP session belongs to
	nextID  int64
}

// NewClient validates cfg. It makes no request.
func NewClient(cfg HTTPConfig) (*Client, error) {
	if cfg.Credentials == nil {
		return nil, ErrNotProvisioned
	}
	origin, err := Origin(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	server := cfg.Server
	if server == "" {
		server = defaultServerName
	}
	if !ValidLaneName(server) {
		return nil, errors.New("invalid MCP server name")
	}
	c := &Client{
		origin:   origin,
		endpoint: origin + "/api/mcp/" + server + "/mcp",
		creds:    cfg.Credentials,
		timeout:  cfg.CallTimeout,
		maxResp:  cfg.MaxResponseBytes,
		anomaly:  cfg.OnAnomaly,
	}
	if c.timeout <= 0 {
		c.timeout = defaultCallTimeout
	}
	if c.maxResp <= 0 {
		c.maxResp = defaultMaxResponse
	}
	hc := &http.Client{}
	if cfg.HTTP != nil {
		cp := *cfg.HTTP
		hc = &cp
	}
	hc.Timeout = c.timeout
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.hc = hc
	return c, nil
}

// Origin validates a platform URL and returns its origin, scheme://host[:port],
// the exact value credential providers are asked about.
func Origin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("the platform URL must be an origin without credentials, path or query")
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return "", errors.New("the platform URL must be https (http is only allowed to a loopback host)")
		}
	default:
		return "", errors.New("the platform URL must be https")
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

// Origin is the origin this client sends its bearer to.
func (c *Client) Origin() string { return c.origin }

func isLoopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ---- JSON-RPC over HTTP ----

type rpcReq struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResp struct {
	ID     json.RawMessage `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code int `json:"code"`
	} `json:"error"`
}

// post sends one JSON-RPC message and returns the response body (nil for a
// 202). op names the operation for error reporting.
func (c *Client) post(ctx context.Context, op, lane string, bearer Bearer, session string, msg rpcReq) ([]byte, string, error) {
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, "", newErr(KindInvalid, op)
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "", newErr(KindInvalid, op)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+bearer.Reveal())
	req.Header.Set("X-AceTeam-Session", lane)
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		// The error text can carry the URL; it is dropped.
		return nil, "", newErr(KindTransient, op)
	}
	defer resp.Body.Close()
	newSession := resp.Header.Get("Mcp-Session-Id")
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, "", newErr(KindUnauthorized, op)
	case resp.StatusCode == http.StatusNotFound && session != "":
		c.dropSession(session)
		return nil, "", newErr(KindTransient, op)
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return nil, "", newErr(KindTransient, op)
	case resp.StatusCode == http.StatusAccepted:
		return nil, newSession, nil
	case resp.StatusCode != http.StatusOK:
		return nil, "", newErr(KindRejected, op)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.maxResp+1))
	if err != nil {
		return nil, "", newErr(KindTransient, op)
	}
	if int64(len(data)) > c.maxResp {
		return nil, "", newErr(KindProtocol, op)
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		data = firstSSEMessage(data)
		if data == nil {
			return nil, "", newErr(KindProtocol, op)
		}
	}
	return data, newSession, nil
}

// firstSSEMessage returns the data of the first "message" event.
func firstSSEMessage(b []byte) []byte {
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), len(b)+1)
	isMsg := true // an event without a type is a message
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "event:"):
			isMsg = strings.TrimSpace(strings.TrimPrefix(line, "event:")) == "message"
		case strings.HasPrefix(line, "data:") && isMsg:
			d := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if d != "" {
				return []byte(d)
			}
		case line == "":
			isMsg = true
		}
	}
	return nil
}

func (c *Client) dropSession(id string) {
	c.mu.Lock()
	if c.session == id {
		c.session = ""
	}
	c.mu.Unlock()
}

func (c *Client) id() *int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	v := c.nextID
	return &v
}

// ensureSession runs the MCP handshake once per lane, and again after the
// platform drops the session.
func (c *Client) ensureSession(ctx context.Context, op, lane string, bearer Bearer) (string, error) {
	c.mu.Lock()
	if c.session != "" && c.lane == lane {
		s := c.session
		c.mu.Unlock()
		return s, nil
	}
	c.mu.Unlock()
	data, sid, err := c.post(ctx, op, lane, bearer, "", rpcReq{JSONRPC: "2.0", ID: c.id(), Method: "initialize", Params: map[string]any{
		"protocolVersion": mcpProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "citadel-lane", "version": "1"},
	}})
	if err != nil {
		return "", err
	}
	var r rpcResp
	if json.Unmarshal(data, &r) != nil || r.Error != nil || r.Result == nil {
		return "", newErr(KindProtocol, op)
	}
	if _, _, err := c.post(ctx, op, lane, bearer, sid, rpcReq{JSONRPC: "2.0", Method: "notifications/initialized"}); err != nil {
		return "", err
	}
	c.mu.Lock()
	c.session, c.lane = sid, lane
	c.mu.Unlock()
	return sid, nil
}

// call invokes one tool and returns the text of its first content block.
func (c *Client) call(ctx context.Context, op, lane, tool string, args map[string]any) (string, error) {
	if err := checkLane(lane); err != nil {
		return "", newErr(KindInvalid, op)
	}
	// The credential is checked before any request is made.
	bearer, err := c.creds.Bearer(ctx, c.origin, lane)
	if err != nil || !bearer.Valid() {
		if errors.Is(err, ErrOriginRefused) {
			return "", ErrOriginRefused
		}
		return "", ErrNotProvisioned
	}
	sid, err := c.ensureSession(ctx, op, lane, bearer)
	if err != nil {
		return "", err
	}
	data, _, err := c.post(ctx, op, lane, bearer, sid, rpcReq{JSONRPC: "2.0", ID: c.id(), Method: "tools/call", Params: map[string]any{
		"name":      tool,
		"arguments": args,
		// Ask the platform not to append claimed inbox messages to this
		// result: a message drained into a send or append result would be
		// marked delivered without any turn ever running it.
		"_meta": map[string]any{inboxDrainMetaKey: "off"},
	}})
	if err != nil {
		return "", err
	}
	var r struct {
		rpcResp
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if json.Unmarshal(data, &r) != nil || r.Error != nil {
		if r.Error != nil && (r.Error.Code == -32001 || r.Error.Code == -32002) {
			return "", newErr(KindUnauthorized, op)
		}
		return "", newErr(KindProtocol, op)
	}
	if len(r.Result.Content) == 0 || r.Result.Content[0].Type != "text" {
		return "", newErr(KindProtocol, op)
	}
	if len(r.Result.Content) > 1 && c.anomaly != nil {
		c.anomaly("extra_content")
	}
	if r.Result.IsError {
		return "", newErr(KindRejected, op)
	}
	return r.Result.Content[0].Text, nil
}

// ---- Platform ----

// Register implements Platform. The lease is never taken over: a name held
// elsewhere is a refusal.
func (c *Client) Register(ctx context.Context, lane string) error {
	text, err := c.call(ctx, "register", lane, "session_register", map[string]any{
		"name": lane, "harness": "other", "takeover": false,
	})
	if err != nil {
		return err
	}
	var r struct {
		Lease json.RawMessage `json:"lease"`
	}
	if json.Unmarshal([]byte(text), &r) != nil || len(r.Lease) == 0 || string(r.Lease) == "null" {
		return newErr(KindProtocol, "register")
	}
	return nil
}

// Inbox implements Platform. It asks for one message; any more that come back
// are returned too, since they are already claimed.
func (c *Client) Inbox(ctx context.Context, lane string) (Inbox, error) {
	text, err := c.call(ctx, "inbox", lane, "session_inbox", map[string]any{
		"drain": true, "limit": 1, "format": "json", "include_delivered": false,
	})
	if err != nil {
		return Inbox{}, err
	}
	var r struct {
		Supervised bool `json:"supervised"`
		Messages   []struct {
			MsgID    string `json:"msg_id"`
			FromName string `json:"from_name"`
			FromRef  string `json:"from_ref"`
			Body     string `json:"body"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(text), &r) != nil || len(r.Messages) > maxInboxBatch {
		return Inbox{}, newErr(KindProtocol, "inbox")
	}
	out := Inbox{Supervised: r.Supervised}
	for _, m := range r.Messages {
		if len(m.Body) > maxMessageBodyBytes {
			m.Body = "" // an over-large body is handed on empty and refused as a prompt
		}
		out.Messages = append(out.Messages, InboxMessage{
			ID: safeToken(m.MsgID, maxMessageIDBytes), From: safeToken(m.FromName, maxSenderBytes),
			FromRef: safeToken(m.FromRef, maxSenderBytes), Body: m.Body,
		})
	}
	return out, nil
}

// safeToken returns s when it is a bounded printable token, else "".
func safeToken(s string, max int) string {
	if s == "" || len(s) > max {
		return ""
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; c <= 0x20 || c >= 0x7f {
			return ""
		}
	}
	return s
}

// Heartbeat implements Platform. It uses the lease-state form, never the
// control-plane session_id form.
func (c *Client) Heartbeat(ctx context.Context, lane string, hb Heartbeat) error {
	// No name: the lane is identified by its credential and the session
	// header, and a name could only matter to a hook-style registration.
	args := map[string]any{}
	switch hb.State {
	case "busy", "idle":
		args["state"] = hb.State
	case "blocked":
		args["state"] = "blocked"
		// The platform ignores a blocked_on outside this grammar, which would
		// silently lose the reason.
		if r := hb.Reason; blockReasonRE.MatchString(r) {
			args["blocked_on"] = "external:" + r
			args["reason"] = clipLine(strings.ReplaceAll(r, "_", " "), maxHeartbeatReason)
		} else {
			args["blocked_on"] = "external:unknown"
		}
	default:
		return newErr(KindInvalid, "heartbeat")
	}
	_, err := c.call(ctx, "heartbeat", lane, "session_heartbeat", args)
	return err
}

var blockReasonRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func clipLine(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	if len(s) > n {
		s = truncateUTF8(s, n)
	}
	return s
}

// AppendEvents implements Platform.
func (c *Client) AppendEvents(ctx context.Context, lane, sessionID string, events []map[string]any) error {
	if !validUUID(sessionID) || len(events) == 0 {
		return newErr(KindInvalid, "append_events")
	}
	_, err := c.call(ctx, "append_events", lane, "session_event_append", map[string]any{"session_id": sessionID, "events": events})
	return err
}

// Send implements Platform. It is a single attempt.
func (c *Client) Send(ctx context.Context, lane string, m Outgoing) error {
	if safeToken(m.To, maxSenderBytes) == "" || m.Body == "" {
		return newErr(KindInvalid, "send")
	}
	args := map[string]any{"to": m.To, "message": m.Body, "on_unreachable": "refuse"}
	if m.ReplyTo != "" {
		args["reply_to"] = m.ReplyTo
	}
	_, err := c.call(ctx, "send", lane, "session_send", args)
	return err
}

func validUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < 36; i++ {
		c := s[i]
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if c != '-' {
				return false
			}
		case (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
		default:
			return false
		}
	}
	return true
}

// truncateUTF8 cuts s to at most n bytes without splitting a rune.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}
