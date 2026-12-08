package docparse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Shared plumbing for backends that call an engine's OpenAI-compatible chat
// endpoint with one base64 image. The engine-specific parts (prompt, extra
// request fields, output mapping) stay in each adapter.

// validateBaseURL checks an adapter's base URL and returns it without a
// trailing slash.
func validateBaseURL(engineName, base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("docparse: invalid %s base URL %q", engineName, base)
	}
	return strings.TrimRight(base, "/"), nil
}

// resolveEndpoint returns the base URL and client an adapter calls with.
//
// With node false (tests and embedders) the base URL may be any http(s) URL and
// a supplied client is kept (copied, with redirects refused). With node true the
// adapter is serving the node's own engine, so it may reach only that engine's
// loopback port: base must be empty (the default http://127.0.0.1:<port>) or
// exactly that address, the client is built here, and a supplied client is
// refused because it could carry a proxy or a dialer that goes elsewhere.
func resolveEndpoint(engineName, base string, port int, node bool, c *http.Client) (string, *http.Client, error) {
	if base == "" {
		base = "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	}
	if !node {
		base, err := validateBaseURL(engineName, base)
		if err != nil {
			return "", nil, err
		}
		return base, guardedClient(c), nil
	}
	if c != nil {
		return "", nil, fmt.Errorf("docparse: %s node adapter does not take a caller HTTP client", engineName)
	}
	base, err := nodeBaseURL(engineName, base, port)
	if err != nil {
		return "", nil, err
	}
	return base, nodeClient(), nil
}

// nodeBaseURL accepts only http://<loopback IP literal>:<the engine's port>,
// with no credentials, path, query or fragment. A name such as "localhost" is
// refused: it resolves through the host's resolver and could point elsewhere.
func nodeBaseURL(engineName, base string, port int) (string, error) {
	return loopbackBaseURL(engineName, base, port)
}

// loopbackBaseURL is nodeBaseURL's rule with the port optional: port > 0 pins
// the engine's own port, port == 0 accepts any valid port (a benchmark aimed at
// a loopback engine it did not start).
func loopbackBaseURL(engineName, base string, port int) (string, error) {
	bad := func(why string) (string, error) {
		return "", fmt.Errorf("docparse: %s base URL %q refused: %s", engineName, base, why)
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return bad("not a URL")
	}
	if u.Scheme != "http" {
		return bad("the node's engine is plain http on loopback")
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return bad("must be a bare host and port")
	}
	addr, err := netip.ParseAddr(u.Hostname())
	if err != nil || !addr.IsLoopback() {
		return bad("host must be a loopback IP address")
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil || p < 1 || p > 65535 {
		return bad("port must be a number from 1 to 65535")
	}
	if port > 0 && p != port {
		return bad(fmt.Sprintf("port must be the engine's own port %d", port))
	}
	return "http://" + net.JoinHostPort(addr.String(), strconv.Itoa(p)), nil
}

var errNotLoopback = errors.New("docparse: refusing to dial a non-loopback address")

// loopbackControl runs after name resolution and before connect on every dial,
// so even a redirect-free request cannot reach another address through a
// resolver answer or a proxy-less transport mistake.
func loopbackControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !ap.Addr().IsLoopback() {
		return errNotLoopback
	}
	return nil
}

// nodeClient is the client for a node engine: no proxy (an HTTP(S)_PROXY
// environment variable must not carry a page elsewhere), loopback-only dials and
// no redirects.
func nodeClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:             nil,
			DialContext:       (&net.Dialer{Timeout: 5 * time.Second, Control: loopbackControl}).DialContext,
			DisableKeepAlives: true,
		},
		CheckRedirect: refuseRedirects,
	}
}

// refuseRedirects stops an engine reply from steering the adapter (and the
// page it carries) to another host.
func refuseRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// guardedClient returns the client an adapter calls with. A nil client gets a
// fresh one. A caller-supplied client is copied, not modified, and the copy
// refuses redirects too: the guarantee is the adapter's, not the caller's.
// Everything else on the caller's client (Transport, Jar, Timeout) is kept.
func guardedClient(c *http.Client) *http.Client {
	if c == nil {
		return &http.Client{CheckRedirect: refuseRedirects}
	}
	cp := *c
	cp.CheckRedirect = refuseRedirects
	return &cp
}

// imageDataURL is the OpenAI-style data URL for one page image.
func imageDataURL(contentType string, data []byte) string {
	return "data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// chatMessage and its parts are the OpenAI chat request shape both adapters
// send: one user message holding an image and a text prompt.
type chatMessage struct {
	Role    string     `json:"role"`
	Content []chatPart `json:"content"`
}

type chatPart struct {
	Type     string     `json:"type"`
	Text     string     `json:"text,omitempty"`
	ImageURL *chatImage `json:"image_url,omitempty"`
}

type chatImage struct {
	URL string `json:"url"`
}

// imagePromptMessage builds the one-message conversation: the page image, then
// the engine's prompt.
func imagePromptMessage(contentType string, data []byte, prompt string) []chatMessage {
	return []chatMessage{{Role: "user", Content: []chatPart{
		{Type: "image_url", ImageURL: &chatImage{URL: imageDataURL(contentType, data)}},
		{Type: "text", Text: prompt},
	}}}
}

// chatReply is the part of a chat completion an adapter maps.
type chatReply struct {
	Model        string
	Content      string
	FinishReason string
}

type chatWire struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// postChat sends body to baseURL/v1/chat/completions and returns the first
// choice. The upstream body is never echoed into an error: it can carry page
// content. The reply is bounded on the wire and by MaxOutputBytes.
func postChat(ctx context.Context, client *http.Client, baseURL, engineName string, body []byte) (*chatReply, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("docparse: %s request: %w", engineName, err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s returned HTTP %d", ErrBadUpstream, engineName, httpResp.StatusCode)
	}
	// JSON escaping can inflate text, so the wire cap is twice the content cap.
	const wireCap = 2 * MaxOutputBytes
	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, wireCap+1))
	if err != nil {
		return nil, fmt.Errorf("docparse: reading %s response: %w", engineName, err)
	}
	if len(raw) > wireCap {
		return nil, fmt.Errorf("%w: response over %d bytes", ErrOutputTooLarge, wireCap)
	}
	var parsed chatWire
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%w: undecodable %s response", ErrBadUpstream, engineName)
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("%w: no choices", ErrBadUpstream)
	}
	content := parsed.Choices[0].Message.Content
	if len(content) > MaxOutputBytes {
		return nil, fmt.Errorf("%w: completion %d bytes", ErrOutputTooLarge, len(content))
	}
	return &chatReply{Model: parsed.Model, Content: content, FinishReason: parsed.Choices[0].FinishReason}, nil
}

// degrade records one degraded reason once.
func (r *Response) degrade(reason string) {
	r.Degraded = true
	for _, existing := range r.DegradedReasons {
		if existing == reason {
			return
		}
	}
	r.DegradedReasons = append(r.DegradedReasons, reason)
}
