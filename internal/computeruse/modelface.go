// Package computeruse holds the node-side pieces of the computer-use runtime
// (citadel-cli#1214 S7). This file is the broker's model face: the one place
// the sandboxed agent container reaches a model, through a per-run stand-in
// credential and only to the node's own loopback gateway.
package computeruse

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/modelpin"
)

const (
	modelFaceChatPath    = "/v1/chat/completions"
	modelFaceModelsPath  = "/v1/models"
	modelFaceMaxBody     = 8 << 20
	modelFaceDeadline    = 30 * time.Minute
	modelFaceWarmRetries = 5
	modelFaceWarmMaxWait = 30 * time.Second
	modelFaceWarmDefault = 5 * time.Second
	modelFaceProbeBytes  = 64 << 10 // a 503 body read to look for model_warming
	modelFaceUsageBytes  = 4 << 20  // a buffered JSON reply scanned for usage
	modelFaceMaxReceipts = 100000
)

// ErrModelFaceConfig means the model face was configured unsafely.
var ErrModelFaceConfig = errors.New("computer-use model face configuration refused")

// ModelReceipt is one caller request that reached the gateway. Tokens are read
// from the engine's own usage block; UsageKnown is false when the reply carried
// none (an error, a cut stream), never a guessed zero.
type ModelReceipt struct {
	Model            string
	Status           int
	Attempts         int // upstream sends, including absorbed model_warming retries
	Streamed         bool
	UsageKnown       bool
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
}

// ModelFaceConfig is one run's model face.
type ModelFaceConfig struct {
	RunID string
	// Models is the run's allowed set; a request naming anything else is refused.
	Models []string
	// Upstream is the gateway origin: http on a loopback IP literal, no path.
	Upstream string
	// Client sends upstream requests; nil builds one. It is copied and never
	// follows a redirect.
	Client *http.Client

	MaxBodyBytes int64
	Deadline     time.Duration
	// WarmingRetries bounds how many times a model_warming 503 is absorbed per
	// request (0 uses the default). Past it the 503 goes to the caller as is.
	WarmingRetries int
	// WarmingMaxWait caps one Retry-After wait (0 uses the default).
	WarmingMaxWait time.Duration
	// Wait is the sleep seam; nil sleeps for real.
	Wait func(context.Context, time.Duration) error
}

// ModelFace is the per-run model handler. It owns no listener; the run spec
// (ListenBridge) binds it to the per-run bridge address.
type ModelFace struct {
	runID    string
	models   map[string]bool
	upstream *url.URL
	client   *http.Client
	maxBody  int64
	deadline time.Duration
	retries  int
	maxWait  time.Duration
	wait     func(context.Context, time.Duration) error
	cred     []byte

	mu       sync.Mutex
	receipts []ModelReceipt
	refused  int
}

// NewModelFace validates cfg. A non-loopback upstream is refused here, so a
// misconfiguration cannot send model traffic anywhere but this node.
func NewModelFace(cfg ModelFaceConfig) (*ModelFace, error) {
	up, err := checkModelUpstream(cfg.Upstream)
	if err != nil || cfg.RunID == "" || len(cfg.Models) == 0 {
		return nil, ErrModelFaceConfig
	}
	set := map[string]bool{}
	for _, m := range cfg.Models {
		if m == "" || len(m) > 256 || strings.ContainsAny(m, "\x00\r\n") {
			return nil, ErrModelFaceConfig
		}
		set[m] = true
	}
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, ErrModelFaceConfig
	}
	f := &ModelFace{
		runID: cfg.RunID, models: set, upstream: up, maxBody: cfg.MaxBodyBytes,
		deadline: cfg.Deadline, retries: cfg.WarmingRetries, maxWait: cfg.WarmingMaxWait,
		wait: cfg.Wait, cred: []byte("sk-cu-" + hex.EncodeToString(raw[:])),
	}
	if f.maxBody <= 0 {
		f.maxBody = modelFaceMaxBody
	}
	if f.deadline <= 0 {
		f.deadline = modelFaceDeadline
	}
	if f.retries <= 0 {
		f.retries = modelFaceWarmRetries
	}
	if f.maxWait <= 0 {
		f.maxWait = modelFaceWarmMaxWait
	}
	if f.wait == nil {
		f.wait = sleepCtx
	}
	f.client = &http.Client{}
	if cfg.Client != nil {
		*f.client = *cfg.Client
	} else {
		f.client.Transport = &http.Transport{Proxy: nil, MaxIdleConns: 4}
	}
	f.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	f.client.Timeout = 0
	return f, nil
}

// Credential is the per-run stand-in the agent presents. It is checked here and
// means nothing anywhere else.
func (f *ModelFace) Credential() string { return string(f.cred) }

// Receipts returns a copy of the per-call receipts so far.
func (f *ModelFace) Receipts() []ModelReceipt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ModelReceipt(nil), f.receipts...)
}

// Refused counts requests turned away before the gateway (credential, route,
// body or model).
func (f *ModelFace) Refused() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.refused
}

func (f *ModelFace) refuse(w http.ResponseWriter, status int, code string) {
	f.mu.Lock()
	f.refused++
	f.mu.Unlock()
	writeModelErr(w, status, code)
}

func (f *ModelFace) record(r ModelReceipt) {
	f.mu.Lock()
	if len(f.receipts) < modelFaceMaxReceipts {
		f.receipts = append(f.receipts, r)
	}
	f.mu.Unlock()
}

func writeModelErr(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `{"error":{"type":"`+code+`"}}`)
}

func (f *ModelFace) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Credential first: a caller without it learns nothing about routes or
	// models and costs no body read.
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") ||
		subtle.ConstantTimeCompare([]byte(auth[0][len("Bearer "):]), f.cred) != 1 ||
		len(r.Header.Values("X-Api-Key")) != 0 {
		f.refuse(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.URL.RawQuery != "" {
		f.refuse(w, http.StatusBadRequest, "query_not_permitted")
		return
	}
	switch {
	case r.URL.Path == modelFaceModelsPath && r.Method == http.MethodGet:
		f.serveModels(w)
		return
	case r.URL.Path != modelFaceChatPath && r.URL.Path != modelFaceModelsPath:
		f.refuse(w, http.StatusNotFound, "not_found")
		return
	case r.Method != http.MethodPost || r.URL.Path != modelFaceChatPath:
		f.refuse(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		f.refuse(w, http.StatusUnsupportedMediaType, "json_required")
		return
	}
	if ce := strings.TrimSpace(r.Header.Get("Content-Encoding")); ce != "" && !strings.EqualFold(ce, "identity") {
		f.refuse(w, http.StatusUnsupportedMediaType, "content_encoding_not_permitted")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, f.maxBody))
	if err != nil {
		f.refuse(w, http.StatusRequestEntityTooLarge, "request_too_large")
		return
	}
	model, ok := modelpin.Requested(body)
	if !ok || !f.models[model] {
		f.refuse(w, http.StatusForbidden, "model_not_permitted")
		return
	}
	f.forward(w, r, body, model)
}

// forward builds the upstream request fresh: only these headers exist there,
// and the gateway admits loopback callers, so no credential is sent at all.
func (f *ModelFace) forward(w http.ResponseWriter, r *http.Request, body []byte, model string) {
	ctx, cancel := context.WithTimeout(r.Context(), f.deadline)
	defer cancel()
	accept := "application/json"
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		accept = "text/event-stream"
	}
	target := *f.upstream
	target.Path = modelFaceChatPath
	rec := ModelReceipt{Model: model}
	for {
		rec.Attempts++
		out, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
		if err != nil {
			writeModelErr(w, http.StatusInternalServerError, "internal")
			return
		}
		out.Header.Set("Content-Type", "application/json")
		out.Header.Set("Accept", accept)
		out.Header.Set("User-Agent", "citadel-computer-use-modelface")
		resp, err := f.client.Do(out)
		if err != nil {
			rec.Status = http.StatusBadGateway
			f.record(rec)
			writeModelErr(w, http.StatusBadGateway, "upstream_unavailable")
			return
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			_ = resp.Body.Close() // a redirect is never followed
			rec.Status = http.StatusBadGateway
			f.record(rec)
			writeModelErr(w, http.StatusBadGateway, "upstream_redirect_refused")
			return
		}
		if resp.StatusCode == http.StatusServiceUnavailable {
			probe, _ := io.ReadAll(io.LimitReader(resp.Body, modelFaceProbeBytes))
			_ = resp.Body.Close()
			if isModelWarming(probe) && rec.Attempts <= f.retries &&
				f.wait(ctx, f.retryAfter(resp.Header.Get("Retry-After"))) == nil {
				continue
			}
			// Bound spent (or not a warming reply): hand the 503 over unchanged.
			rec.Status = resp.StatusCode
			f.record(rec)
			copyReplyHeaders(w, resp)
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(probe)
			return
		}
		defer resp.Body.Close()
		rec.Status = resp.StatusCode
		rec.Streamed = strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
		copyReplyHeaders(w, resp)
		w.WriteHeader(resp.StatusCode)
		tap := &usageTap{stream: rec.Streamed}
		rc := http.NewResponseController(w)
		buf := make([]byte, 32<<10)
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				tap.write(buf[:n])
				if _, werr := w.Write(buf[:n]); werr != nil {
					rerr = werr
				} else {
					_ = rc.Flush()
				}
			}
			if rerr != nil {
				break
			}
		}
		rec.PromptTokens, rec.CompletionTokens, rec.TotalTokens, rec.UsageKnown = tap.result()
		f.record(rec)
		return
	}
}

// retryAfter reads a Retry-After seconds value, capped at the configured wait.
func (f *ModelFace) retryAfter(h string) time.Duration {
	d := modelFaceWarmDefault
	if s, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && s > 0 {
		d = time.Duration(s) * time.Second
	}
	if d > f.maxWait {
		d = f.maxWait
	}
	return d
}

// isModelWarming recognizes the gateway's model_warming 503 body.
func isModelWarming(b []byte) bool {
	var doc struct {
		Status string `json:"status"`
		Error  struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	return json.Unmarshal(b, &doc) == nil && (doc.Status == "model_warming" || doc.Error.Type == "model_warming")
}

func copyReplyHeaders(w http.ResponseWriter, resp *http.Response) {
	for _, k := range []string{"Content-Type", "Retry-After", "Cache-Control"} {
		if v := resp.Header.Get(k); v != "" {
			w.Header().Set(k, v)
		}
	}
}

// serveModels answers from the run's own set; the gateway is never asked, so
// the agent cannot discover a model the run may not use.
func (f *ModelFace) serveModels(w http.ResponseWriter) {
	type entry struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	list := struct {
		Object string  `json:"object"`
		Data   []entry `json:"data"`
	}{Object: "list", Data: []entry{}}
	ids := make([]string, 0, len(f.models))
	for m := range f.models {
		ids = append(ids, m)
	}
	sort.Strings(ids)
	for _, m := range ids {
		list.Data = append(list.Data, entry{ID: m, Object: "model", OwnedBy: "citadel-computer-use"})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(list)
}

// usageTap reads the usage block out of a reply as it streams through: the
// last SSE data line carrying one, or the buffered JSON body (capped).
type usageTap struct {
	stream        bool
	partial, body []byte
	p, c, t       int64
	known         bool
}

func (u *usageTap) write(b []byte) {
	if !u.stream {
		if room := modelFaceUsageBytes - len(u.body); room > 0 {
			u.body = append(u.body, b[:min(room, len(b))]...)
		}
		return
	}
	u.partial = append(u.partial, b...)
	for {
		i := bytes.IndexByte(u.partial, '\n')
		if i < 0 {
			break
		}
		u.line(u.partial[:i])
		u.partial = u.partial[i+1:]
	}
	if len(u.partial) > modelFaceProbeBytes {
		u.partial = nil // an oversized line carries no usage worth the memory
	}
}

func (u *usageTap) line(l []byte) {
	if d, ok := bytes.CutPrefix(bytes.TrimSpace(l), []byte("data:")); ok {
		u.parse(bytes.TrimSpace(d))
	}
}

func (u *usageTap) parse(b []byte) {
	var doc struct {
		Usage *struct {
			P int64 `json:"prompt_tokens"`
			C int64 `json:"completion_tokens"`
			T int64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(b, &doc) == nil && doc.Usage != nil {
		u.p, u.c, u.t, u.known = doc.Usage.P, doc.Usage.C, doc.Usage.T, true
		if u.t == 0 {
			u.t = u.p + u.c
		}
	}
}

func (u *usageTap) result() (p, c, t int64, known bool) {
	if u.stream {
		u.line(u.partial)
	} else {
		u.parse(u.body)
	}
	return u.p, u.c, u.t, u.known
}

// checkModelUpstream accepts only http://<loopback IP literal>[:port].
func checkModelUpstream(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.Host == "" || u.User != nil || u.RawQuery != "" ||
		u.Fragment != "" || (u.Path != "" && u.Path != "/") || strings.ContainsAny(raw, "\r\n\x00 ") {
		return nil, ErrModelFaceConfig
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return nil, ErrModelFaceConfig
	}
	return &url.URL{Scheme: "http", Host: u.Host}, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
