package platform

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// NetworkCaptureV1 is the status capability value for NetworkRead. Only a
// session whose effect guard is running reports it: the capture reads the
// Network events that guard already enables, and never enables its own.
const NetworkCaptureV1 = "network_capture_v1"

const (
	// networkCaptureEntries bounds the finished requests kept per session, and
	// separately the requests still in flight.
	networkCaptureEntries = 500
	// DefaultNetworkReadLimit applies when a read names no limit.
	DefaultNetworkReadLimit = 100
	maxCapturedURL          = 2048
	redactedValue           = "REDACTED"
)

// ErrNetworkCaptureUnavailable refuses a read on a session with no capture.
var ErrNetworkCaptureUnavailable = errors.New("network_capture_unavailable: this browser session has no running effect guard, which network capture requires")

// NetworkEntry is one finished request. It has no headers and no bodies, and
// URL has already been through redactCapturedURL.
type NetworkEntry struct {
	Seq           uint64        `json:"seq"`
	Method        string        `json:"method"`
	URL           string        `json:"url"`
	Status        int           `json:"status"`
	Type          string        `json:"type"`
	Size          int64         `json:"size"`
	Timing        NetworkTiming `json:"timing"`
	Failure       string        `json:"failure,omitempty"`
	BlockedReason string        `json:"blocked_reason,omitempty"`
}

// NetworkTiming holds the start time and the milliseconds from it to the
// response headers and to the end. An unknown duration is omitted.
type NetworkTiming struct {
	StartedAt  string   `json:"started_at"`
	ResponseMS *float64 `json:"response_ms,omitempty"`
	DurationMS *float64 `json:"duration_ms,omitempty"`
}

// NetworkReadResult is one page of entries. NextSeq is the value to pass as
// since_seq to read what follows.
type NetworkReadResult struct {
	Entries []NetworkEntry `json:"entries"`
	NextSeq uint64         `json:"next_seq"`
}

type pendingRequest struct {
	entry   NetworkEntry
	session string
	order   uint64
	start   float64 // CDP monotonic seconds
}

// networkCapture is a session's in-memory request log. A request gets its seq
// when it finishes, so an entry never changes after a reader has seen it.
type networkCapture struct {
	mu      sync.Mutex
	seq     uint64
	order   uint64
	entries []NetworkEntry
	pending map[string]*pendingRequest
}

func newNetworkCapture() *networkCapture {
	return &networkCapture{pending: make(map[string]*pendingRequest)}
}

type capturedResponse struct {
	Status            int     `json:"status"`
	EncodedDataLength float64 `json:"encodedDataLength"`
}

// networkEvent decodes only what an entry holds. Headers and post data are in
// the same messages and are deliberately not named here.
type networkEvent struct {
	RequestID string  `json:"requestId"`
	Type      string  `json:"type"`
	Timestamp float64 `json:"timestamp"`
	WallTime  float64 `json:"wallTime"`
	Request   struct {
		Method string `json:"method"`
		URL    string `json:"url"`
	} `json:"request"`
	RedirectResponse  *capturedResponse `json:"redirectResponse"`
	Response          capturedResponse  `json:"response"`
	EncodedDataLength float64           `json:"encodedDataLength"`
	ErrorText         string            `json:"errorText"`
	BlockedReason     string            `json:"blockedReason"`
}

// observe records one Network event. It returns nothing on purpose: an event
// it cannot read is dropped and must never affect the effect guard.
func (c *networkCapture) observe(session, method string, params json.RawMessage) {
	if c == nil {
		return
	}
	switch method {
	case "Network.requestWillBeSent", "Network.responseReceived", "Network.loadingFinished", "Network.loadingFailed":
	default:
		return
	}
	var e networkEvent
	if json.Unmarshal(params, &e) != nil || e.RequestID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.pending[e.RequestID]
	if method == "Network.requestWillBeSent" {
		if p != nil && e.RedirectResponse != nil {
			// Each redirect hop is its own request under the same id.
			p.entry.Status = e.RedirectResponse.Status
			p.entry.Size = capturedSize(e.RedirectResponse.EncodedDataLength)
			p.entry.Timing.ResponseMS = p.since(e.Timestamp)
			c.finish(e.RequestID, p, e.Timestamp)
		}
		c.begin(session, e)
		return
	}
	if p == nil {
		return
	}
	switch method {
	case "Network.responseReceived":
		p.entry.Status = e.Response.Status
		p.entry.Timing.ResponseMS = p.since(e.Timestamp)
		if t := capturedToken(e.Type); t != "" {
			p.entry.Type = t
		}
	case "Network.loadingFinished":
		p.entry.Size = capturedSize(e.EncodedDataLength)
		c.finish(e.RequestID, p, e.Timestamp)
	case "Network.loadingFailed":
		p.entry.Failure = "failed"
		if netErrorPattern.MatchString(e.ErrorText) {
			p.entry.Failure = e.ErrorText
		}
		p.entry.BlockedReason = capturedToken(e.BlockedReason)
		c.finish(e.RequestID, p, e.Timestamp)
	}
}

func (c *networkCapture) begin(session string, e networkEvent) {
	if _, replaced := c.pending[e.RequestID]; !replaced && len(c.pending) >= networkCaptureEntries {
		// Record the oldest request as it stands, with no duration, rather
		// than hold an unbounded number of requests that never end.
		var oldest string
		for id, p := range c.pending {
			if oldest == "" || p.order < c.pending[oldest].order {
				oldest = id
			}
		}
		c.finish(oldest, c.pending[oldest], 0)
	}
	started := time.Now()
	if e.WallTime > 0 && e.WallTime < 1e11 {
		started = time.UnixMilli(int64(e.WallTime * 1000))
	}
	c.order++
	c.pending[e.RequestID] = &pendingRequest{
		session: session, order: c.order, start: e.Timestamp,
		entry: NetworkEntry{
			Method: capturedToken(e.Request.Method),
			URL:    redactCapturedURL(e.Request.URL),
			Type:   capturedToken(e.Type),
			Timing: NetworkTiming{StartedAt: started.UTC().Format(time.RFC3339Nano)},
		},
	}
}

func (c *networkCapture) finish(id string, p *pendingRequest, at float64) {
	delete(c.pending, id)
	p.entry.Timing.DurationMS = p.since(at)
	c.seq++
	p.entry.Seq = c.seq
	if len(c.entries) >= networkCaptureEntries {
		c.entries = c.entries[1:]
	}
	c.entries = append(c.entries, p.entry)
}

// detach ends the requests of a closed page or frame: no event will.
func (c *networkCapture) detach(session string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, p := range c.pending {
		if p.session == session {
			p.entry.Failure = "target_closed"
			c.finish(id, p, 0)
		}
	}
}

func (c *networkCapture) read(since uint64, limit int) NetworkReadResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := NetworkReadResult{Entries: []NetworkEntry{}, NextSeq: since}
	for _, e := range c.entries {
		if e.Seq <= since {
			continue
		}
		if len(out.Entries) == limit {
			break
		}
		out.Entries = append(out.Entries, e)
		out.NextSeq = e.Seq
	}
	return out
}

// NetworkRead returns up to limit finished requests with a seq above since,
// oldest first. Like every scripted read it is refused while a human drives.
func (m *CobrowseSessionManager) NetworkRead(id string, since uint64, limit int) (NetworkReadResult, error) {
	s, err := m.sessionForAction(id)
	if err != nil {
		return NetworkReadResult{}, err
	}
	if _, err := s.requireDrivablePort(); err != nil {
		return NetworkReadResult{}, err
	}
	s.mu.Lock()
	c := s.networkCaptureLocked()
	s.mu.Unlock()
	if c == nil {
		return NetworkReadResult{}, ErrNetworkCaptureUnavailable
	}
	return c.read(since, limit), nil
}

// networkCaptureLocked is the running capture, or nil. Status and NetworkRead
// both use it, so the capability is reported exactly when a read works.
func (s *cobrowseSession) networkCaptureLocked() *networkCapture {
	if s.effectWatcher == nil || s.effectWatcher.closed.Load() {
		return nil
	}
	return s.effectWatcher.capture
}

func (p *pendingRequest) since(at float64) *float64 {
	if p.start <= 0 || at < p.start {
		return nil
	}
	ms := (at - p.start) * 1000
	return &ms
}

func capturedSize(n float64) int64 {
	if n < 0 || n > 1<<53 {
		return 0
	}
	return int64(n)
}

var (
	netErrorPattern      = regexp.MustCompile(`^net::[A-Z0-9_]{1,64}(\.[A-Za-z]{1,32})?$`)
	capturedTokenPattern = regexp.MustCompile(`^[A-Za-z-]{1,40}$`)
	pathParamPattern     = regexp.MustCompile(`;([^=;/]*)=([^;/]*)`)
)

// capturedToken admits only a short bare word: a page can choose a request's
// method, so it is not free text.
func capturedToken(s string) string {
	if !capturedTokenPattern.MatchString(s) {
		return ""
	}
	return s
}

// secretNameParts mark a parameter whose value is replaced when its name
// contains one of them. The first line is the contract's list.
var secretNameParts = []string{
	"token", "key", "secret", "signature", "auth", "session", "code", "password",
	"sig", "passwd", "pwd", "credential", "jwt", "saml",
}

func namesSecret(s string) bool {
	s = strings.ToLower(s)
	for _, part := range secretNameParts {
		if strings.Contains(s, part) {
			return true
		}
	}
	return false
}

// redactCapturedURL is the only way a URL enters the capture. It drops
// userinfo and the fragment, replaces the value of a secret-named query or
// path parameter, and reduces a non-web URL to its scheme, because a data:
// URL is itself a body. Path segments are kept.
func redactCapturedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return u.Scheme + ":"
	}
	var b strings.Builder
	b.WriteString(u.Scheme + "://" + u.Host)
	b.WriteString(pathParamPattern.ReplaceAllStringFunc(u.EscapedPath(), func(param string) string {
		name, value, _ := strings.Cut(param, "=")
		return name + "=" + redactParam(name, value)
	}))
	sep := "?"
	for _, field := range strings.Split(u.RawQuery, "&") {
		if field == "" {
			continue
		}
		if b.Len() > maxCapturedURL {
			break
		}
		b.WriteString(sep)
		sep = "&"
		name, value, named := strings.Cut(field, "=")
		if !named {
			// A bare field has no name to judge, so it is treated as a value.
			b.WriteString(redactedValue)
			continue
		}
		b.WriteString(name + "=" + redactParam(name, value))
	}
	out := b.String()
	if len(out) > maxCapturedURL {
		out = out[:maxCapturedURL]
	}
	return strings.ToValidUTF8(out, "")
}

// redactParam returns value, or the placeholder when the name marks a secret
// or the value itself carries one (a nested URL or JSON object, encoded any
// number of times). Anything it cannot decode is replaced.
func redactParam(name, value string) string {
	decodedName, ok := decodeFully(name)
	if !ok || namesSecret(decodedName) {
		return redactedValue
	}
	decoded, ok := decodeFully(value)
	if !ok || (strings.ContainsAny(decoded, "={") && namesSecret(decoded)) {
		return redactedValue
	}
	return value
}

func decodeFully(s string) (string, bool) {
	for i := 0; i < 4; i++ {
		next, err := url.QueryUnescape(s)
		if err != nil {
			return s, false
		}
		if next == s {
			return s, true
		}
		s = next
	}
	return s, false
}
