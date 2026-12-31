// Package appdrive drives a native mobile app through an Appium 2 server
// (citadel-cli#2745, slice A1 of the app explorer).
//
// This file is the W3C WebDriver client: it talks to a local Appium sidecar,
// opens one session per app, and exposes the primitives the explorer needs
// (launch, terminate, source, screenshot, tap, scroll, back, type, alerts).
// It is stdlib only and every edge is the HTTP server it is pointed at, so the
// tests run it against a fake WebDriver server.
//
// What it decides:
//   - NewClient only accepts a plain http loopback origin: the Appium sidecar
//     is local, and nothing here may be pointed at another host.
//   - Only idempotent reads are retried on a transport error (a device on
//     Wi-Fi drops briefly); an action that may already have reached the device
//     (tap, type, launch) is never retried.
//   - Session.Type refuses a secure text field before any text is sent
//     (ErrSecureField), and the normalized source never carries a secure
//     field's value.
//   - Every response body is read through a size cap, and WebDriver error
//     stack traces are dropped.
//
// Not here yet: managing the sidecar process, device discovery and the CLI.
package appdrive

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
	"net/url"
	"strings"
	"time"
)

// Defaults suited to a physical device on Wi-Fi: commands can be slow and a
// first session start builds and launches WebDriverAgent.
const (
	DefaultRequestTimeout = 90 * time.Second
	DefaultSessionTimeout = 10 * time.Minute
	DefaultReadRetries    = 3
	DefaultRetryBackoff   = 2 * time.Second

	// MaxResponseBytes bounds any single WebDriver response (a screenshot of
	// a large tablet in base64 is the biggest legitimate one).
	MaxResponseBytes = 64 << 20
)

// ErrSecureField is returned by Session.Type when the target is a secure
// text field. Nothing is typed.
var ErrSecureField = errors.New("appdrive: refusing to type into a secure text field")

// ErrNoAlert is returned by Session.DismissAlert when no alert is open.
var ErrNoAlert = errors.New("appdrive: no alert is open")

// WebDriverError is a W3C error reply. The stack trace is never kept.
type WebDriverError struct {
	Status  int
	Code    string
	Message string
}

func (e *WebDriverError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("appdrive: webdriver %s (http %d)", e.Code, e.Status)
	}
	return fmt.Sprintf("appdrive: webdriver %s (http %d): %s", e.Code, e.Status, e.Message)
}

// IsWebDriverCode reports whether err is a WebDriverError with this code.
func IsWebDriverCode(err error, code string) bool {
	var we *WebDriverError
	return errors.As(err, &we) && we.Code == code
}

// Options tune a Client. The zero value uses the defaults above.
type Options struct {
	RequestTimeout time.Duration
	SessionTimeout time.Duration
	ReadRetries    int
	RetryBackoff   time.Duration
	// HTTPClient replaces the transport (tests). Its Timeout is ignored:
	// per-request deadlines come from RequestTimeout.
	HTTPClient *http.Client
}

// Client talks to one Appium server.
type Client struct {
	base *url.URL
	hc   *http.Client
	opts Options
}

// NewClient validates the Appium origin (plain http, loopback host) and
// returns a client for it.
func NewClient(origin string, opts Options) (*Client, error) {
	u, err := url.Parse(origin)
	if err != nil {
		return nil, fmt.Errorf("appdrive: appium url: %w", err)
	}
	if u.Scheme != "http" {
		return nil, fmt.Errorf("appdrive: appium url must be http, got %q", u.Scheme)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("appdrive: appium url must not carry userinfo, a query or a fragment")
	}
	if !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("appdrive: appium url must be a loopback address, got %q", u.Hostname())
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = DefaultRequestTimeout
	}
	if opts.SessionTimeout <= 0 {
		opts.SessionTimeout = DefaultSessionTimeout
	}
	if opts.ReadRetries < 0 {
		opts.ReadRetries = 0
	} else if opts.ReadRetries == 0 {
		opts.ReadRetries = DefaultReadRetries
	}
	if opts.RetryBackoff <= 0 {
		opts.RetryBackoff = DefaultRetryBackoff
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Transport: &http.Transport{Proxy: nil}}
	}
	// Never follow a redirect: a WebDriver server has no reason to send one.
	cp := *hc
	cp.Timeout = 0
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{base: u, hc: &cp, opts: opts}, nil
}

func isLoopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// Status reports whether the server answers /status as ready.
func (c *Client) Status(ctx context.Context) (bool, error) {
	var v struct {
		Ready bool `json:"ready"`
	}
	if err := c.do(ctx, http.MethodGet, "/status", nil, &v, true, c.opts.RequestTimeout); err != nil {
		return false, err
	}
	return v.Ready, nil
}

// do runs one WebDriver command and decodes the reply's "value" into out.
// idempotent commands are retried on a transport error.
func (c *Client) do(ctx context.Context, method, path string, body any, out any, idempotent bool, timeout time.Duration) error {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("appdrive: encode request: %w", err)
		}
		payload = b
	}
	attempts := 1
	if idempotent {
		attempts += c.opts.ReadRetries
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			t := time.NewTimer(c.opts.RetryBackoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
		}
		raw, status, err := c.roundTrip(ctx, method, path, payload, timeout)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		return decodeReply(raw, status, out)
	}
	return lastErr
}

func (c *Client) roundTrip(ctx context.Context, method, path string, payload []byte, timeout time.Duration) ([]byte, int, error) {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(rctx, method, c.base.String()+path, rd)
	if err != nil {
		return nil, 0, fmt.Errorf("appdrive: build request: %w", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("appdrive: %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, 0, fmt.Errorf("appdrive: read reply: %w", err)
	}
	if len(raw) > MaxResponseBytes {
		return nil, resp.StatusCode, fmt.Errorf("appdrive: reply over %d bytes", MaxResponseBytes)
	}
	return raw, resp.StatusCode, nil
}

func decodeReply(raw []byte, status int, out any) error {
	var env struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		if status >= 400 {
			return &WebDriverError{Status: status, Code: "unknown error"}
		}
		return fmt.Errorf("appdrive: reply is not JSON (http %d)", status)
	}
	if status >= 400 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(env.Value, &e)
		if e.Error == "" {
			e.Error = "unknown error"
		}
		return &WebDriverError{Status: status, Code: e.Error, Message: clip(e.Message, 512)}
	}
	if out == nil || len(env.Value) == 0 {
		return nil
	}
	if err := json.Unmarshal(env.Value, out); err != nil {
		return fmt.Errorf("appdrive: decode reply: %w", err)
	}
	return nil
}

func clip(s string, n int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// Platform builds the capabilities for one automation backend. iOS
// (XCUITest) is the only one so far; Android (UiAutomator2) is meant to be
// another implementation.
type Platform interface {
	Name() string
	Capabilities(t Target) map[string]any
}

// Target names the device and app a session drives.
type Target struct {
	UDID     string // device or simulator id; empty lets Appium pick
	BundleID string // app to drive; empty starts on the home screen
	// RealDevice is true for a paired physical device (USB or network).
	RealDevice bool
}

// IOS is the XCUITest (WebDriverAgent) platform.
type IOS struct {
	// WDALaunchTimeout bounds WebDriverAgent start on the device.
	WDALaunchTimeout time.Duration
}

func (IOS) Name() string { return "ios" }

func (p IOS) Capabilities(t Target) map[string]any {
	wda := p.WDALaunchTimeout
	if wda <= 0 {
		wda = 4 * time.Minute
	}
	caps := map[string]any{
		"platformName":                "iOS",
		"appium:automationName":       "XCUITest",
		"appium:noReset":              true,
		"appium:newCommandTimeout":    300,
		"appium:wdaLaunchTimeout":     wda.Milliseconds(),
		"appium:wdaConnectionTimeout": wda.Milliseconds(),
		"appium:autoAcceptAlerts":     false,
		"appium:autoDismissAlerts":    false,
	}
	if t.UDID != "" {
		caps["appium:udid"] = t.UDID
	}
	if t.BundleID != "" {
		caps["appium:bundleId"] = t.BundleID
	}
	return caps
}

// Session is one open WebDriver session.
type Session struct {
	c  *Client
	id string
}

// ID is the WebDriver session id.
func (s *Session) ID() string { return s.id }

// NewSession opens a session for t on p.
func (c *Client) NewSession(ctx context.Context, p Platform, t Target) (*Session, error) {
	if t.BundleID != "" && !validBundleID(t.BundleID) {
		return nil, fmt.Errorf("appdrive: invalid bundle id %q", t.BundleID)
	}
	body := map[string]any{
		"capabilities": map[string]any{
			"alwaysMatch": p.Capabilities(t),
			"firstMatch":  []any{map[string]any{}},
		},
	}
	var v struct {
		SessionID string `json:"sessionId"`
	}
	if err := c.do(ctx, http.MethodPost, "/session", body, &v, false, c.opts.SessionTimeout); err != nil {
		return nil, err
	}
	if !validSessionID(v.SessionID) {
		return nil, errors.New("appdrive: server returned no usable session id")
	}
	return &Session{c: c, id: v.SessionID}, nil
}

func validSessionID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

// validBundleID accepts reverse-DNS style ids (letters, digits, '.', '-').
func validBundleID(id string) bool {
	if id == "" || len(id) > 255 || strings.HasPrefix(id, ".") || strings.HasSuffix(id, ".") {
		return false
	}
	for _, r := range id {
		if !(r == '.' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return true
}

func (s *Session) path(p string) string { return "/session/" + s.id + p }

func (s *Session) cmd(ctx context.Context, method, p string, body, out any, idempotent bool) error {
	return s.c.do(ctx, method, s.path(p), body, out, idempotent, s.c.opts.RequestTimeout)
}

func (s *Session) execute(ctx context.Context, script string, arg map[string]any, out any) error {
	args := []any{}
	if arg != nil {
		args = append(args, arg)
	}
	return s.cmd(ctx, http.MethodPost, "/execute/sync", map[string]any{"script": script, "args": args}, out, false)
}

// Close deletes the session.
func (s *Session) Close(ctx context.Context) error {
	return s.cmd(ctx, http.MethodDelete, "", nil, nil, false)
}

// Launch starts (or brings to the foreground) the app.
func (s *Session) Launch(ctx context.Context, bundleID string) error {
	if !validBundleID(bundleID) {
		return fmt.Errorf("appdrive: invalid bundle id %q", bundleID)
	}
	return s.execute(ctx, "mobile: launchApp", map[string]any{"bundleId": bundleID}, nil)
}

// Terminate stops the app.
func (s *Session) Terminate(ctx context.Context, bundleID string) error {
	if !validBundleID(bundleID) {
		return fmt.Errorf("appdrive: invalid bundle id %q", bundleID)
	}
	return s.execute(ctx, "mobile: terminateApp", map[string]any{"bundleId": bundleID}, nil)
}

// RawSource returns the driver's XML page source.
func (s *Session) RawSource(ctx context.Context) (string, error) {
	var src string
	if err := s.cmd(ctx, http.MethodGet, "/source", nil, &src, true); err != nil {
		return "", err
	}
	return src, nil
}

// Source returns the normalized accessibility tree.
func (s *Session) Source(ctx context.Context) (*Node, error) {
	src, err := s.RawSource(ctx)
	if err != nil {
		return nil, err
	}
	return ParseIOSSource([]byte(src))
}

var pngMagic = []byte("\x89PNG\r\n\x1a\n")

// Screenshot returns the screen as PNG bytes.
func (s *Session) Screenshot(ctx context.Context) ([]byte, error) {
	var b64 string
	if err := s.cmd(ctx, http.MethodGet, "/screenshot", nil, &b64, true); err != nil {
		return nil, err
	}
	png, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("appdrive: screenshot is not base64: %w", err)
	}
	if !bytes.HasPrefix(png, pngMagic) {
		return nil, errors.New("appdrive: screenshot is not a PNG")
	}
	return png, nil
}

// findElement resolves a ref to a WebDriver element id.
func (s *Session) findElement(ctx context.Context, ref string) (string, error) {
	using, value, err := ParseRef(ref)
	if err != nil {
		return "", err
	}
	var v map[string]string
	if err := s.cmd(ctx, http.MethodPost, "/element", map[string]string{"using": using, "value": value}, &v, true); err != nil {
		return "", err
	}
	for _, k := range []string{"element-6066-11e4-a52e-4f735466cecf", "ELEMENT"} {
		if id := v[k]; id != "" && validSessionID(id) {
			return id, nil
		}
	}
	return "", errors.New("appdrive: server returned no usable element id")
}

// Tap taps the element ref names.
func (s *Session) Tap(ctx context.Context, ref string) error {
	id, err := s.findElement(ctx, ref)
	if err != nil {
		return err
	}
	return s.cmd(ctx, http.MethodPost, "/element/"+id+"/click", map[string]any{}, nil, false)
}

// Direction is a scroll direction.
type Direction string

const (
	Up    Direction = "up"
	Down  Direction = "down"
	Left  Direction = "left"
	Right Direction = "right"
)

// Scroll scrolls the current screen.
func (s *Session) Scroll(ctx context.Context, d Direction) error {
	switch d {
	case Up, Down, Left, Right:
	default:
		return fmt.Errorf("appdrive: invalid scroll direction %q", d)
	}
	return s.execute(ctx, "mobile: scroll", map[string]any{"direction": string(d)}, nil)
}

// Back navigates back (on iOS the driver taps the navigation bar's back button).
func (s *Session) Back(ctx context.Context) error {
	return s.cmd(ctx, http.MethodPost, "/back", map[string]any{}, nil, false)
}

// Type enters text into the element ref names. A secure text field is
// refused with ErrSecureField and nothing is sent.
func (s *Session) Type(ctx context.Context, ref, text string) error {
	id, err := s.findElement(ctx, ref)
	if err != nil {
		return err
	}
	var typ string
	if err := s.cmd(ctx, http.MethodGet, "/element/"+id+"/attribute/type", nil, &typ, true); err != nil {
		return fmt.Errorf("appdrive: cannot check the field type: %w", err)
	}
	if isSecureType(typ) {
		return ErrSecureField
	}
	return s.cmd(ctx, http.MethodPost, "/element/"+id+"/value", map[string]any{"text": text}, nil, false)
}

// Alert is an open system or app alert.
type Alert struct {
	Text    string   `json:"text"`
	Buttons []string `json:"buttons"`
}

// Alert returns the open alert, or nil when there is none.
func (s *Session) Alert(ctx context.Context) (*Alert, error) {
	var text string
	if err := s.cmd(ctx, http.MethodGet, "/alert/text", nil, &text, true); err != nil {
		if IsWebDriverCode(err, "no such alert") {
			return nil, nil
		}
		return nil, err
	}
	var buttons []string
	if err := s.execute(ctx, "mobile: alert", map[string]any{"action": "getButtons"}, &buttons); err != nil {
		return nil, err
	}
	return &Alert{Text: text, Buttons: buttons}, nil
}

// DismissAlert answers the open alert: "accept", "dismiss", or the label of
// one of its buttons.
func (s *Session) DismissAlert(ctx context.Context, choice string) error {
	arg := map[string]any{}
	switch choice {
	case "accept", "dismiss":
		arg["action"] = choice
	case "":
		return errors.New("appdrive: an alert choice is required")
	default:
		arg["action"] = "accept"
		arg["buttonLabel"] = choice
	}
	err := s.execute(ctx, "mobile: alert", arg, nil)
	if IsWebDriverCode(err, "no such alert") {
		return ErrNoAlert
	}
	return err
}
