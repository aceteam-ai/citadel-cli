// Package lanegateway holds the node-side half of a lane run's gateway access
// (citadel-cli#2207): a per-run forwarder that owns the real lane key, and the
// identity rules that keep that key out of the harness's reach. It imports
// nothing from internal/lanerun; lanerun adapts it to its Gateway seam.
//
// The harness gets a per-run stand-in credential and the forwarder's address:
// loopback for a host lane, the per-run bridge gateway for a lane container.
// The forwarder checks the stand-in, throws away every credential
// header the caller sent, pins the model and adds the real key to a request it
// builds itself.
package lanegateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/modelpin"
)

// TraceHeader carries the run's trace id on every upstream request, set by
// the forwarder itself (a caller-supplied value is dropped). The gateway uses
// it to attribute a request's cost to the run that made it.
const TraceHeader = "X-Lane-Run-Id"

const (
	defaultMaxBody       = 8 << 20
	defaultHeaderTimeout = 150 * time.Second
	defaultDeadline      = 30 * time.Minute
	maxModelsBytes       = 1 << 20
	maxReceipts          = 100000
	stopGrace            = 2 * time.Second
	// defaultListenHost keeps a host-lane forwarder off every interface. A
	// lane container's per-run bridge passes the bridge's gateway address
	// instead (Config.Listen).
	defaultListenHost = "127.0.0.1"
	modelsPath        = "/v1/models"
)

var (
	// ErrUpstreamRejected means the upstream refused the real key.
	ErrUpstreamRejected = errors.New("lane gateway rejected the credential")
	// ErrUpstream means the upstream could not be used.
	ErrUpstream = errors.New("lane gateway unavailable")
	// ErrConfig means the forwarder was configured unsafely.
	ErrConfig = errors.New("lane forwarder configuration refused")
)

// Receipt is one request that reached the upstream. Model is the pinned model:
// the forwarder never sends another, so it is what the upstream was asked for.
// TraceID is the value of TraceHeader on that request, so a local receipt and
// the upstream's cost record can be joined.
type Receipt struct {
	TraceID string
	Model   string
	Status  int
}

// Config is one run's forwarder.
type Config struct {
	RunID string
	// Model is the only model a request may name.
	Model string
	// TraceID is the value of TraceHeader on every upstream request. Empty
	// uses RunID. It is the per-run identity the gateway attributes cost to.
	TraceID string
	// Upstream is the gateway origin: https, or http on a loopback host (tests).
	// It carries no path, query, fragment or credentials.
	Upstream string
	// Listen is the host address the forwarder binds. Empty binds loopback. A
	// lane container passes its per-run bridge's gateway address, which must be
	// loopback, private or link-local: the forwarder is never exposed on a
	// public address or a wildcard.
	Listen string
	// Key is the real lane credential. The forwarder keeps its own copy and
	// zeroes it at Close; the caller zeroes its own.
	Key []byte
	// Client sends upstream requests; nil builds one. Whatever is supplied is
	// copied and never follows a redirect.
	Client *http.Client

	MaxBodyBytes  int64
	HeaderTimeout time.Duration
	Deadline      time.Duration
}

// Forwarder is a running per-run forwarder.
type Forwarder struct {
	traceID, model string
	upstream       *url.URL
	client         *http.Client
	maxBody        int64
	hdrTimeout     time.Duration
	deadline       time.Duration

	cred []byte // the per-run stand-in credential the caller must present

	mu       sync.Mutex
	key      []byte
	closed   bool
	receipts []Receipt
	refused  int

	ln   net.Listener
	srv  *http.Server
	done chan struct{}
}

// Start binds 127.0.0.1 on a free port and serves until Close.
func Start(cfg Config) (*Forwarder, error) {
	up, err := checkUpstream(cfg.Upstream)
	if err != nil {
		return nil, err
	}
	host, err := checkListen(cfg.Listen)
	if err != nil {
		return nil, err
	}
	if cfg.RunID == "" || cfg.Model == "" || len(cfg.Key) == 0 {
		return nil, ErrConfig
	}
	traceID := cfg.TraceID
	if traceID == "" {
		traceID = cfg.RunID
	}
	if !validTraceID(traceID) {
		return nil, ErrConfig
	}
	cred, err := newCredential()
	if err != nil {
		return nil, ErrConfig
	}
	f := &Forwarder{
		traceID: traceID, model: cfg.Model, upstream: up, cred: cred,
		key: append([]byte(nil), cfg.Key...), maxBody: cfg.MaxBodyBytes,
		hdrTimeout: cfg.HeaderTimeout, deadline: cfg.Deadline, done: make(chan struct{}),
	}
	if f.maxBody <= 0 {
		f.maxBody = defaultMaxBody
	}
	if f.hdrTimeout <= 0 {
		f.hdrTimeout = defaultHeaderTimeout
	}
	if f.deadline <= 0 {
		f.deadline = defaultDeadline
	}
	f.client = upstreamClient(cfg.Client)
	ln, err := net.Listen("tcp4", net.JoinHostPort(host, "0"))
	if err != nil {
		zero(f.key)
		return nil, ErrConfig
	}
	if a, ok := ln.Addr().(*net.TCPAddr); !ok || !lanebindableIP(a.IP) {
		_ = ln.Close()
		zero(f.key)
		return nil, ErrConfig
	}
	f.ln = ln
	f.srv = &http.Server{
		Handler:           f,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       30 * time.Second,
		// No WriteTimeout: a model stream can run for minutes. The per-request
		// deadline bounds it instead.
	}
	go func() {
		defer close(f.done)
		_ = f.srv.Serve(ln)
	}()
	return f, nil
}

// Addr is the bound loopback address.
func (f *Forwarder) Addr() string { return f.ln.Addr().String() }

// Credential is the per-run stand-in key. It is the only thing the forwarder
// accepts from a caller, and it is useless anywhere else.
func (f *Forwarder) Credential() string { return string(f.cred) }

// TraceID is the per-run trace id the forwarder sends upstream in TraceHeader.
func (f *Forwarder) TraceID() string { return f.traceID }

// Receipts returns a copy of the receipts so far.
func (f *Forwarder) Receipts() []Receipt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Receipt(nil), f.receipts...)
}

// Refused counts requests the forwarder turned away (credential, route, body or
// model). They never reach the upstream.
func (f *Forwarder) Refused() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refused
}

// Close stops listening, ends in-flight requests and zeroes the real key. It is
// safe to call more than once.
func (f *Forwarder) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		<-f.done
		return nil
	}
	f.closed = true
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), stopGrace)
	defer cancel()
	_ = f.srv.Shutdown(ctx)
	_ = f.srv.Close() // anything still streaming after the grace period
	<-f.done
	f.mu.Lock()
	zero(f.key)
	f.key = nil
	f.mu.Unlock()
	return nil
}

func (f *Forwarder) realKey() ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || len(f.key) == 0 {
		return nil, false
	}
	return append([]byte(nil), f.key...), true
}

func (f *Forwarder) refuse() {
	f.mu.Lock()
	f.refused++
	f.mu.Unlock()
}

func (f *Forwarder) record(status int) {
	f.mu.Lock()
	if len(f.receipts) < maxReceipts {
		f.receipts = append(f.receipts, Receipt{TraceID: f.traceID, Model: f.model, Status: status})
	}
	f.mu.Unlock()
}

// routes is the whole POST surface: exact paths, POST only.
var routes = map[string]bool{
	"/v1/chat/completions": true, // OpenAI wire
	"/v1/messages":         true, // Anthropic wire
}

func writeErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":{"type":"`+code+`"}}`)
}

// presented returns the credential a caller offered, from either header the
// supported wires use. Both headers present with different values is refused.
func presented(h http.Header) (string, bool) {
	auth := h.Values("Authorization")
	keys := h.Values("X-Api-Key")
	if len(auth) > 1 || len(keys) > 1 {
		return "", false
	}
	var fromAuth, fromKey string
	if len(auth) == 1 {
		const p = "Bearer "
		if !strings.HasPrefix(auth[0], p) {
			return "", false
		}
		fromAuth = auth[0][len(p):]
	}
	if len(keys) == 1 {
		fromKey = keys[0]
	}
	switch {
	case fromAuth != "" && fromKey != "" && fromAuth != fromKey:
		return "", false
	case fromAuth != "":
		return fromAuth, true
	case fromKey != "":
		return fromKey, true
	}
	return "", false
}

func (f *Forwarder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The credential comes first: a caller without it learns nothing about
	// routes or models and costs the forwarder no body read.
	got, ok := presented(r.Header)
	if !ok || subtle.ConstantTimeCompare([]byte(got), f.cred) != 1 {
		f.refuse()
		writeErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.URL.Path == modelsPath {
		if r.Method != http.MethodGet {
			f.refuse()
			w.Header().Set("Allow", http.MethodGet)
			writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		if r.URL.RawQuery != "" {
			f.refuse()
			writeErr(w, http.StatusBadRequest, "query_not_permitted")
			return
		}
		f.serveModels(w)
		return
	}
	if !routes[r.URL.Path] {
		f.refuse()
		writeErr(w, http.StatusNotFound, "not_found")
		return
	}
	if r.Method != http.MethodPost {
		f.refuse()
		w.Header().Set("Allow", http.MethodPost)
		writeErr(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	query := ""
	switch r.URL.RawQuery {
	case "":
	case "beta=true": // sent by some Anthropic clients; the only query forwarded
		query = "?beta=true"
	default:
		f.refuse()
		writeErr(w, http.StatusBadRequest, "query_not_permitted")
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		f.refuse()
		writeErr(w, http.StatusUnsupportedMediaType, "json_required")
		return
	}
	if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		f.refuse()
		writeErr(w, http.StatusUnsupportedMediaType, "content_encoding_not_permitted")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, f.maxBody))
	if err != nil {
		f.refuse()
		writeErr(w, http.StatusRequestEntityTooLarge, "request_too_large")
		return
	}
	// The model is pinned, never rewritten: a body naming anything else (or no
	// model, or one the upstream could read differently) is refused and the
	// upstream never sees it.
	if got, ok := modelpin.Requested(body); !ok || got != f.model {
		f.refuse()
		writeErr(w, http.StatusForbidden, "model_not_permitted")
		return
	}
	key, ok := f.realKey()
	if !ok {
		writeErr(w, http.StatusServiceUnavailable, "closed")
		return
	}
	defer zero(key)

	ctx, cancel := context.WithTimeout(r.Context(), f.deadline)
	defer cancel()
	target := *f.upstream
	target.Path = r.URL.Path
	target.RawQuery = strings.TrimPrefix(query, "?")
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal")
		return
	}
	// A fresh request: only these headers exist upstream. Nothing the caller
	// sent (credentials, cookies, forwarding headers) is copied.
	out.Header.Set("Content-Type", "application/json")
	out.Header.Set("User-Agent", "citadel-lane-forwarder")
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		out.Header.Set("Accept", "text/event-stream")
	} else {
		out.Header.Set("Accept", "application/json")
	}
	for _, h := range []string{"Anthropic-Version", "Anthropic-Beta"} {
		if v := r.Header.Get(h); v != "" && len(v) <= 256 && !strings.ContainsAny(v, "\r\n\x00") {
			out.Header.Set(h, v)
		}
	}
	out.Header.Set(TraceHeader, f.traceID)
	out.Header.Set("Authorization", "Bearer "+string(key))
	out.Header.Set("X-Api-Key", string(key))

	stop := time.AfterFunc(f.hdrTimeout, cancel)
	resp, err := f.client.Do(out)
	stop.Stop()
	if err != nil {
		f.record(http.StatusBadGateway)
		writeErr(w, http.StatusBadGateway, "upstream_unavailable")
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// A redirect is never followed: it could carry the key to another host.
		f.record(http.StatusBadGateway)
		writeErr(w, http.StatusBadGateway, "upstream_redirect_refused")
		return
	}
	f.record(resp.StatusCode)
	for _, k := range []string{"Content-Type", "Retry-After", "Cache-Control"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if rerr != nil {
			return
		}
	}
}

// Models asks the upstream which models this key can use. It is the runner's
// own call (not a route the harness can reach).
func (f *Forwarder) Models(ctx context.Context) ([]string, error) {
	key, ok := f.realKey()
	if !ok {
		return nil, ErrUpstream
	}
	defer zero(key)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	target := *f.upstream
	target.Path = "/v1/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, ErrUpstream
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "citadel-lane-forwarder")
	req.Header.Set(TraceHeader, f.traceID)
	req.Header.Set("Authorization", "Bearer "+string(key))
	req.Header.Set("X-Api-Key", string(key))
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, ErrUpstream
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, ErrUpstreamRejected
	case resp.StatusCode != http.StatusOK:
		return nil, ErrUpstream
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsBytes+1))
	if err != nil || len(raw) > maxModelsBytes {
		return nil, ErrUpstream
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return nil, ErrUpstream
	}
	ids := make([]string, 0, len(doc.Data))
	for _, m := range doc.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// serveModels answers the harness's model listing from the run itself. It
// never asks the upstream, so the harness cannot discover a model the run may
// not use: the only id in the list is the pinned one.
func (f *Forwarder) serveModels(w http.ResponseWriter) {
	id, err := json.Marshal(f.model)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, `{"object":"list","data":[{"id":`+string(id)+`,"object":"model","owned_by":"citadel-lane"}]}`)
}

// checkListen returns the IPv4 host the forwarder may bind. An empty value is
// loopback. A container lane names its per-run bridge's gateway address;
// anything but a loopback, private or link-local address is refused, so a
// configuration mistake cannot put the real key on a public interface or a
// wildcard address.
func checkListen(raw string) (string, error) {
	if raw == "" {
		return defaultListenHost, nil
	}
	if strings.ContainsAny(raw, " \t\r\n\x00") || strings.Contains(raw, "/") {
		return "", ErrConfig
	}
	ip := net.ParseIP(raw)
	if ip == nil || ip.To4() == nil || !lanebindableIP(ip) {
		return "", ErrConfig
	}
	return ip.String(), nil
}

// lanebindableIP is the closed set of addresses the forwarder may listen on.
func lanebindableIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
}

// validTraceID bounds the value the forwarder puts in a header: a non-empty
// token of at most 128 characters, so a caller-supplied run or trace id can
// never inject a header or an empty attributed value.
func validTraceID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '_', c == ':', c == '-':
		default:
			return false
		}
	}
	return true
}

func checkUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || strings.ContainsAny(raw, "\r\n\x00 ") {
		return nil, ErrConfig
	}
	switch u.Scheme {
	case "https":
	case "http":
		if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
			return nil, ErrConfig
		}
	default:
		return nil, ErrConfig
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// upstreamClient copies base (or builds a client) and forbids redirects.
func upstreamClient(base *http.Client) *http.Client {
	c := &http.Client{}
	if base != nil {
		*c = *base
	} else {
		c.Transport = &http.Transport{Proxy: nil, ResponseHeaderTimeout: 0, MaxIdleConns: 4}
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.Timeout = 0
	return c
}

func newCredential() ([]byte, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("lane credential: %w", err)
	}
	return []byte("sk-lane-" + hex.EncodeToString(b[:])), nil
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
