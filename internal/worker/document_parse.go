// internal/worker/document_parse.go
//
// DOCUMENT_PARSE job handler (citadel-cli#2298, slice 3). Parses one page image
// (or PDF page, for an engine that takes one) with this node's document_parse
// engine and answers with the docparse.Response contract: Markdown, structured
// blocks, page metadata.
//
// # Why a job type of its own, not a route on llm_inference
//
// OCR already reaches unlimited-ocr through llm_inference (backend
// "unlimited-ocr"). That path is a chat-completions proxy: the caller builds the
// engine's prompt and image content part, gets the engine's raw text back, and
// the result is runner-signed as an `inference` receipt. A document parse is a
// different contract: the node owns the prompt and the engine's native format
// (region markers, DocLang), adapts it, and returns one engine-independent
// Response. Folding that into llm_inference would put a second output shape
// behind a streaming chat handler, and give granite-docling (which is not a chat
// backend) no entry at all. llm_inference's unlimited-ocr route stays as it is.
//
// # Input: inline, not staged
//
// The page rides the payload as base64 in `bytes_b64`, like document_rasterize's
// PDF (whose page images are exactly what this takes) and the stage_file bytes.
// The staged-file route (FILE_FETCH into the workspace) needs Linux anonymous
// staging, a workspace and the default-deny Files permission, none of which
// document parsing otherwise touches; requiring them would make a parser node
// grant Files just to be asked about a page. `bytes_b64` is already a
// jobprivacy secret key, so every retained rendering of the job drops it, the
// direct-Redis ack deletes the stream entry that carried it, and nothing here
// logs it.
//
// Payload:
//
//	bytes_b64     string  the page, standard base64 (decoded at most docparse.MaxInputBytes)
//	content_type  string  image/png, image/jpeg, image/webp or application/pdf
//	engine        string  optional document_parse engine; see below
//	page          int     optional 1-based page number echoed in the result
//	max_tokens    int     optional generation bound (0 = engine default)
//
// Result: the docparse.Response fields as the job output.
//
// # Selection and swapping
//
// docparse.ResolveEngine picks the engine against what is installed right now
// (a compose-file stat, status.InstalledDocumentParseEngines): the request's
// engine, else the node default (config.DocumentParse), else the single
// installed parser. A parser that is installed but not running is made resident
// by the node's one SwapManager; while it loads the job answers with the same
// model_warming result llm_inference uses.
//
// # Gating
//
// Like llm_inference there is no per-node-stream requirement: the job reaches
// only this node's own loopback engine (docparse.NodeBackend), takes the page
// from the payload and touches no file, credential or device. It is advertised
// only while a parser is installed (CanHandle), runs in the GPU-bound inference
// lane (gpuBoundJobTypes) and is refused on a setup-page PC.
package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/config"
	"github.com/aceteam-ai/citadel-cli/internal/docparse"
	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/internal/jobprivacy"
	"github.com/aceteam-ai/citadel-cli/internal/status"
)

// documentParseBytesKey is the payload field carrying the page. It is
// jobprivacy.BytesKey on purpose: that key is dropped from every retained copy
// of every job (TestDocumentParsePageBytesAreNeverRetained).
const documentParseBytesKey = jobprivacy.BytesKey

// Reasons carried on a DOCUMENT_PARSE refusal.
const (
	docParseReasonInvalid       = "invalid_request"
	docParseReasonEngine        = "engine_selection"
	docParseReasonConfig        = "document_parse_config_invalid"
	docParseReasonModelMismatch = "model_not_served"
	docParseReasonNotInstalled  = "engine_not_installed"
	docParseReasonUnsupported   = "unsupported_input"
	docParseReasonEngineFailed  = "engine_failed"
)

// DocumentParseConfig wires a DocumentParseHandler to the node. Every edge is
// injectable; the zero value of an optional field takes the production default.
type DocumentParseConfig struct {
	// ConfigDir is the node's manifest/services directory, where engine compose
	// files are materialized. Empty means nothing is installed.
	ConfigDir string
	// NodeDir returns the machine-convergent node config dir holding
	// document-parse.yaml. Nil means no node default.
	NodeDir func() string

	// Swapper makes an installed-but-stopped parser resident. Nil when hotswap
	// is disabled: the job then needs the engine already running.
	Swapper modelSwapper
	// LocalEngines reports the running engines and their served models.
	// Default: status.DiscoverLocalEngines.
	LocalEngines func(context.Context) []status.LocalEngine

	// Installed lists the installed document_parse engines. Default:
	// status.InstalledDocumentParseEngines(ConfigDir).
	Installed func() []status.DocumentParseEngine
	// Default loads the node default. Default: config.LoadDocumentParse(NodeDir()).
	Default func() (*config.DocumentParse, error)
	// Backend builds the adapter for an engine and model. Default:
	// docparse.NodeBackend, which dials only the engine's loopback port.
	Backend func(engineName, model string) (docparse.Backend, error)
	// BaseURL is the engine's readiness-probe base URL. Default: the engine's own
	// loopback port.
	BaseURL func(engineName string) string
	// Record notes a request routed to an engine, for idle detection. Default:
	// status.RecordEngineRequest.
	Record func(engineName string)

	// Log receives progress lines. It is never given payload bytes.
	Log func(format string, args ...any)
}

// DocumentParseHandler serves DOCUMENT_PARSE.
type DocumentParseHandler struct {
	cfg DocumentParseConfig
}

// NewDocumentParseHandler builds the handler, defaulting every unset edge.
func NewDocumentParseHandler(cfg DocumentParseConfig) *DocumentParseHandler {
	if cfg.LocalEngines == nil {
		cfg.LocalEngines = status.DiscoverLocalEngines
	}
	if cfg.Installed == nil {
		dir := cfg.ConfigDir
		cfg.Installed = func() []status.DocumentParseEngine { return status.InstalledDocumentParseEngines(dir) }
	}
	if cfg.Default == nil {
		nodeDir := cfg.NodeDir
		cfg.Default = func() (*config.DocumentParse, error) {
			if nodeDir == nil {
				return &config.DocumentParse{}, nil
			}
			return config.LoadDocumentParse(nodeDir())
		}
	}
	if cfg.Backend == nil {
		cfg.Backend = docparse.NodeBackend
	}
	if cfg.BaseURL == nil {
		cfg.BaseURL = func(name string) string {
			return fmt.Sprintf("http://127.0.0.1:%d", engine.HostPortForName(name))
		}
	}
	if cfg.Record == nil {
		cfg.Record = status.RecordEngineRequest
	}
	if cfg.Log == nil {
		cfg.Log = func(string, ...any) {}
	}
	return &DocumentParseHandler{cfg: cfg}
}

// WithSwapper attaches the node's model-hotswap manager, the same single
// instance llm_inference uses (a second one would break single-flight). Call it
// only with a non-nil manager; leaving it unset is the hotswap-off behavior.
func (h *DocumentParseHandler) WithSwapper(s modelSwapper) *DocumentParseHandler {
	h.cfg.Swapper = s
	return h
}

// CanHandle answers true for DOCUMENT_PARSE only while a document_parse engine
// is installed, so the node advertises the job type exactly when it can serve it.
func (h *DocumentParseHandler) CanHandle(jobType string) bool {
	return jobType == JobTypeDocumentParse && len(h.cfg.Installed()) > 0
}

type documentParsePayload struct {
	data        []byte
	contentType string
	engine      string
	page        int
	maxTokens   int
}

// Bounds on the short string fields, checked before either is echoed or looked up.
const (
	maxDocParseEngineNameLen  = 64
	maxDocParseContentTypeLen = 100
)

// parseDocumentParsePayload reads the payload. Its errors name the offending
// field and never quote a value: the payload carries a user's document.
func parseDocumentParsePayload(payload map[string]any) (*documentParsePayload, error) {
	p := &documentParsePayload{}
	b64, _ := payload[documentParseBytesKey].(string)
	if b64 == "" {
		return nil, fmt.Errorf("%s is required", documentParseBytesKey)
	}
	if len(b64) > base64.StdEncoding.EncodedLen(docparse.MaxInputBytes) {
		return nil, fmt.Errorf("%w: page is over %d bytes", docparse.ErrInputTooLarge, docparse.MaxInputBytes)
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("%s is not valid base64", documentParseBytesKey)
	}
	p.data = data
	p.contentType, _ = payload["content_type"].(string)
	if p.contentType == "" {
		return nil, errors.New("content_type is required")
	}
	// The value is echoed in refusal text; a media type is short.
	if len(p.contentType) > maxDocParseContentTypeLen {
		return nil, errors.New("content_type is too long")
	}
	if v, present := payload["engine"]; present {
		name, ok := v.(string)
		if !ok || len(name) > maxDocParseEngineNameLen {
			return nil, errors.New("engine must be a short string")
		}
		p.engine = name
	}
	if p.page, err = docParseInt(payload, "page"); err != nil {
		return nil, err
	}
	if p.maxTokens, err = docParseInt(payload, "max_tokens"); err != nil {
		return nil, err
	}
	return p, nil
}

// docParseInt reads an optional integer payload field (absent is 0).
func docParseInt(payload map[string]any, key string) (int, error) {
	v, present := payload[key]
	if !present || v == nil {
		return 0, nil
	}
	bad := fmt.Errorf("%s must be an integer", key)
	switch n := v.(type) {
	case float64:
		if n != math.Trunc(n) || math.Abs(n) > math.MaxInt32 {
			return 0, bad
		}
		return int(n), nil
	case int:
		return n, nil
	case int64:
		if n > math.MaxInt32 || n < math.MinInt32 {
			return 0, bad
		}
		return int(n), nil
	case json.Number:
		i, err := n.Int64()
		if err != nil || i > math.MaxInt32 || i < math.MinInt32 {
			return 0, bad
		}
		return int(i), nil
	}
	return 0, bad
}

// Execute implements JobHandler.
func (h *DocumentParseHandler) Execute(ctx context.Context, job *Job, _ StreamWriter) (*JobResult, error) {
	p, err := parseDocumentParsePayload(job.Payload)
	if err != nil {
		return docParseRefusal(docParseReasonInvalid, err), nil
	}
	req := docparse.Request{
		Data: p.data, ContentType: p.contentType, Engine: p.engine,
		Options: docparse.Options{MaxTokens: p.maxTokens, PageNumber: p.page},
	}
	if _, err := req.Validate(); err != nil {
		return docParseRefusal(docParseReasonInvalid, err), nil
	}

	installed := h.cfg.Installed()
	names := make([]string, 0, len(installed))
	byName := make(map[string]status.DocumentParseEngine, len(installed))
	for _, e := range installed {
		names = append(names, e.Engine)
		byName[e.Engine] = e
	}

	// The node default always supplies the model for the engine it names, so an
	// explicit request for the default engine gets the same model as an
	// unspecific one. It decides the engine only when the request names none, so
	// a damaged document-parse.yaml refuses just that case: an explicit request
	// proceeds on the installed model, and the file is never guessed around for
	// an unspecific one.
	var def config.DocumentParse
	d, defErr := h.cfg.Default()
	if defErr == nil && d != nil {
		def = *d
	}
	if p.engine == "" && defErr != nil {
		return docParseRefusal(docParseReasonConfig, fmt.Errorf("the node's document parse default cannot be read: %w", defErr)), nil
	}
	selected, err := docparse.ResolveEngine(nil, p.engine, def.Default, names)
	if err != nil {
		switch {
		case errors.Is(err, docparse.ErrEngineNotInstalled), errors.Is(err, docparse.ErrDefaultNotInstalled), errors.Is(err, docparse.ErrNoBackend):
			// Another node may have it; a job aimed at this node fails.
			return docParseUnserved(job, docParseReasonNotInstalled, err), nil
		default:
			return docParseRefusal(docParseReasonEngine, err), nil
		}
	}

	model, asked := byName[selected].Model, "this node's "+selected+" install is set up for"
	if def.Default == selected && def.Model != "" {
		model, asked = def.Model, "the node's document parse default asks for"
	}

	if res := h.makeResident(ctx, job, selected, model); res != nil {
		return res, nil
	}
	served, mismatch := h.servedModel(ctx, selected, model, asked)
	if mismatch != nil {
		return docParseRefusal(docParseReasonModelMismatch, mismatch), nil
	}
	if served != "" {
		model = served
	}

	if res := h.waitReady(ctx, job, selected, model); res != nil {
		return res, nil
	}

	backend, err := h.cfg.Backend(selected, model)
	if err != nil {
		return docParseRefusal(docParseReasonEngine, fmt.Errorf("cannot build the %s adapter: %w", selected, err)), nil
	}
	h.cfg.Record(selected)
	h.cfg.Log("DOCUMENT_PARSE %s: parsing %d bytes with %s (%s)", job.ID, len(p.data), selected, p.contentType)

	resp, err := docparse.ParseWith(ctx, backend, req)
	if err != nil {
		return h.parseFailure(selected, model, err), nil
	}
	out, err := responseOutput(resp)
	if err != nil {
		return docParseRefusal(docParseReasonEngineFailed, errors.New("the parse result could not be encoded")), nil
	}
	return &JobResult{Status: JobStatusSuccess, Output: out}, nil
}

// makeResident asks the node's swap manager to make the parser resident, with
// llm_inference's error mapping, or checks it is running when hotswap is off. It
// returns the job result to send instead of parsing, or nil when the engine is
// resident and ready to be probed.
func (h *DocumentParseHandler) makeResident(ctx context.Context, job *Job, selected, model string) *JobResult {
	if h.cfg.Swapper == nil {
		for _, e := range h.cfg.LocalEngines(ctx) {
			if e.Name == selected {
				return nil
			}
		}
		return docParseUnserved(job, "backend_unavailable", fmt.Errorf("%s is installed but not running and model hotswap is off", selected))
	}
	outcome, err := h.cfg.Swapper.EnsureResident(ctx, selected, model)
	if err != nil {
		var rateErr *SwapRateLimitedError
		if errors.As(err, &rateErr) {
			return docParseUnserved(job, "swap_rate_limited", err)
		}
		var preflightErr *SwapPreflightBlockedError
		if errors.As(err, &preflightErr) {
			return docParseUnserved(job, preflightErr.Reason, err)
		}
		return docParseUnserved(job, "model_unavailable", fmt.Errorf("model hotswap failed: %w", err))
	}
	if !outcome.Ready {
		return modelWarmingResult(model, outcome.ETASeconds, outcome.RetryAfterSeconds, outcome.WarmingFor)
	}
	return nil
}

// servedModel compares the model the node means to use with what the running
// engine reports serving. EnsureResident returns as soon as the container is up
// whatever model it carries, so a node default that asks for the 500M while the
// 2B runs would otherwise send an id the engine rejects.
//
// An engine that restricts its models (granite-docling) is held to the model the
// node asked for: a different size produces different output, so it is refused
// (mismatch != nil) rather than served silently, and the engine is not
// restarted. Any other engine takes the one model it reports. served is the model
// the adapter should send ("" keeps model).
//
// asked says where model came from, for the refusal text.
func (h *DocumentParseHandler) servedModel(ctx context.Context, selected, model, asked string) (served string, mismatch error) {
	var reported []string
	for _, e := range h.cfg.LocalEngines(ctx) {
		if e.Name == selected {
			reported = e.Models
			break
		}
	}
	if len(reported) == 0 {
		return "", nil // not reported yet; the readiness gate decides
	}
	for _, m := range reported {
		if m == model {
			return "", nil
		}
	}
	if engine.AllowedModels(selected) != nil {
		return "", fmt.Errorf("%s is running %s, but %s %s; restart it with that model or change the setting",
			selected, strings.Join(reported, ", "), asked, model)
	}
	if len(reported) == 1 {
		return reported[0], nil
	}
	return "", nil
}

// waitReady runs llm_inference's readiness gate against the engine's loopback
// port: a container that is up is not an engine that is serving.
func (h *DocumentParseHandler) waitReady(ctx context.Context, job *Job, selected, model string) *JobResult {
	gate := &LLMInferenceHandler{
		baseURLs:   map[string]string{selected: h.cfg.BaseURL(selected)},
		httpClient: &http.Client{Transport: &http.Transport{Proxy: nil}, CheckRedirect: refuseDocParseRedirect},
		swapper:    h.cfg.Swapper,
	}
	err := gate.ensureEngineReady(ctx, selected)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errEngineWarming):
		return modelWarmingResult(model, engineWarmETA(selected), 0, model)
	default:
		return docParseUnserved(job, "engine_unavailable", err)
	}
}

func refuseDocParseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// parseFailure maps an adapter error to a job result. Nothing here quotes the
// payload: adapter errors name sizes and statuses, never page content.
func (h *DocumentParseHandler) parseFailure(selected, model string, err error) *JobResult {
	switch {
	case errors.Is(err, docparse.ErrUnsupportedContentType), errors.Is(err, docparse.ErrContentTypeMismatch),
		errors.Is(err, docparse.ErrInputTooLarge), errors.Is(err, docparse.ErrEmptyInput), errors.Is(err, docparse.ErrInvalidOptions):
		return docParseRefusal(docParseReasonUnsupported, err)
	case errors.Is(err, docparse.ErrUnknownEngine):
		return docParseRefusal(docParseReasonEngine, err)
	case isEngineNotServing(err):
		// The engine dropped the connection mid-load: the typed warming answer,
		// never a raw socket string (the llm_inference rule).
		return modelWarmingResult(model, engineWarmETA(selected), 0, model)
	}
	return &JobResult{
		Status: JobStatusFailure,
		Error:  fmt.Errorf("document parse with %s failed: %w", selected, err),
		Output: map[string]any{"status": "document_parse_failed", "reason": docParseReasonEngineFailed, "engine": selected},
	}
}

// docParseUnserved is engineUnservedResult with one difference for a job aimed
// at this node by name (payload target_node): it is a terminal refusal, not the
// Nack engineUnservedResult returns. Nobody else will take such a job and a retry
// presents the same payload to the same node, so on direct Redis a Nack would
// leave the page in the pending list until the stale-reclaim floor (hours) before
// the DLQ. A refusal is acknowledged now, which also deletes the entry. An
// untargeted job stays a retry another node may take (and the requeue deletes the
// entry it leaves behind). llm_inference keeps its own behavior.
func docParseUnserved(job *Job, reason string, err error) *JobResult {
	if target, _ := job.Payload["target_node"].(string); target != "" {
		return docParseRefusal(reason, fmt.Errorf("engine not serving on targeted node: %w", err))
	}
	return engineUnservedResult(job, reason, err)
}

// docParseRefusal is a terminal refusal: a retry presents the same payload and
// cannot pass, so the runner records it once and acknowledges the delivery (which
// also removes the page from the stream).
func docParseRefusal(reason string, err error) *JobResult {
	return &JobResult{
		Status: JobStatusTerminalFailure,
		Error:  err,
		Output: map[string]any{"status": "document_parse_refused", "reason": reason, "error": err.Error()},
	}
}

// responseOutput renders a docparse.Response as the job output map.
func responseOutput(resp *docparse.Response) (map[string]any, error) {
	raw, err := json.Marshal(resp)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

var _ JobHandler = (*DocumentParseHandler)(nil)
