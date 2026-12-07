package docparse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/services"
)

// GraniteDoclingEngine is the registry name this adapter serves.
const GraniteDoclingEngine = "granite-docling"

// GraniteDoclingMaxTokens is both the default and the ceiling of the engine's
// generation for this backend. vLLM refuses a request whose prompt tokens plus
// max_tokens exceed the served context, and the compose file serves 8192 by
// default (GRANITE_DOCLING_MAX_MODEL_LEN) while a page image takes a share of
// that, so the contract's own default (DefaultMaxTokens, 8192) would fail every
// call. A caller asking for more is clamped to this; a page that needs more
// comes back degraded as output_truncated rather than as an upstream error.
// TestGraniteDoclingMaxTokensFitComposeContext pins the relationship to the
// compose default.
const GraniteDoclingMaxTokens = 4096

// MaxLocationResolution bounds GraniteDoclingConfig.LocationResolution. Real
// grids are a few hundred to a few thousand units; the cap keeps the box
// arithmetic far from int64 overflow and rejects a nonsense config early.
const MaxLocationResolution = 1 << 20

// DefaultGraniteDoclingPrompt is the literal prompt the model cards give: the
// page image plus `<doclang>`.
const DefaultGraniteDoclingPrompt = "<doclang>"

// GraniteDoclingConfig configures the adapter. Every field is optional.
type GraniteDoclingConfig struct {
	// BaseURL is the engine's OpenAI-compatible root, e.g.
	// http://127.0.0.1:8218. Default: the citadel-owned loopback host port.
	BaseURL string
	// Model is the served model id sent as "model": exactly one of
	// engine.GraniteDoclingModel2B or engine.GraniteDoclingModel500M.
	// Default: the registry's default model for granite-docling (the 2B).
	Model string
	// Prompt overrides DefaultGraniteDoclingPrompt.
	Prompt string
	// LocationResolution is the side of the grid location tokens (<location value="N"/>) use; 0 means
	// DefaultDocLangResolution, and it may not exceed MaxLocationResolution.
	LocationResolution int
	// HTTPClient is used for the call. Default: a client that refuses
	// redirects. A supplied client is copied and the copy refuses redirects
	// too. Its Timeout is not relied on; the context carries the deadline.
	HTTPClient *http.Client
	// Node marks the adapter as serving this node's own engine (see
	// NodeBackend): it may dial only the engine's loopback port, BaseURL must
	// be empty or exactly that address, and HTTPClient must be nil.
	Node bool
}

// GraniteDocling adapts the granite-docling engine (vLLM serving Granite
// Docling V2, OpenAI chat with a base64 image_url) into the docparse contract.
//
// Request. One user message: the page image, then the prompt "<doclang>".
// Decoding is greedy and keeps special tokens, because DocLang's location
// tokens are special tokens. max_tokens is GraniteDoclingMaxTokens by default
// and never above it (see that constant). Callers render PDF pages to images first (the
// model is trained at about 144 DPI); this backend accepts images only.
//
// Mapping. The reply is DocLang (the V2 markup the engine emits; the older
// DocTags forms read too). parseDocLang turns it into blocks (title,
// text, list, table, formula, figure, code, page furniture) with boxes scaled
// from the location grid onto 0..GridSize, and into Markdown. Location tokens
// are page-relative, so geometry survives an unmeasurable page (WebP). The
// response is Degraded, with the reason, when the markup has unknown tags, is
// malformed, carries unusable geometry, has no geometry at all, is not DocLang
// at all, or stopped at the token limit.
type GraniteDocling struct {
	baseURL    string
	model      string
	prompt     string
	resolution int
	client     *http.Client
}

var _ Backend = (*GraniteDocling)(nil)

// NewGraniteDocling builds the adapter.
func NewGraniteDocling(cfg GraniteDoclingConfig) (*GraniteDocling, error) {
	base, client, err := resolveEndpoint(GraniteDoclingEngine, cfg.BaseURL, services.GraniteDoclingHostPort, cfg.Node, cfg.HTTPClient)
	if err != nil {
		return nil, err
	}
	model := cfg.Model
	if model == "" {
		if e, ok := engine.Default().Lookup(GraniteDoclingEngine); ok && e.Spec().DefaultModel != nil {
			model = *e.Spec().DefaultModel
		}
	}
	if model == "" {
		return nil, errors.New("docparse: no model for granite-docling")
	}
	if !engine.ModelAllowed(GraniteDoclingEngine, model) {
		return nil, fmt.Errorf("docparse: %q is not a granite-docling model (allowed: %s)", model, strings.Join(engine.AllowedModels(GraniteDoclingEngine), ", "))
	}
	if cfg.LocationResolution < 0 || cfg.LocationResolution > MaxLocationResolution {
		return nil, fmt.Errorf("docparse: location resolution %d outside 0..%d", cfg.LocationResolution, MaxLocationResolution)
	}
	prompt := cfg.Prompt
	if prompt == "" {
		prompt = DefaultGraniteDoclingPrompt
	}
	return &GraniteDocling{
		baseURL:    base,
		model:      model,
		prompt:     prompt,
		resolution: cfg.LocationResolution,
		client:     client,
	}, nil
}

// Engine implements Backend.
func (a *GraniteDocling) Engine() string { return GraniteDoclingEngine }

// Accepts implements Backend: images only.
func (a *GraniteDocling) Accepts(contentType string) bool {
	switch normalizeContentType(contentType) {
	case ContentTypePNG, ContentTypeJPEG, ContentTypeWebP:
		return true
	}
	return false
}

type doclingChatRequest struct {
	Model            string        `json:"model"`
	Messages         []chatMessage `json:"messages"`
	MaxTokens        int           `json:"max_tokens"`
	Temperature      float64       `json:"temperature"`
	SkipSpecialToken bool          `json:"skip_special_tokens"`
}

// Parse implements Backend.
func (a *GraniteDocling) Parse(ctx context.Context, req Request) (*Response, error) {
	ct, err := req.Validate()
	if err != nil {
		return nil, err
	}
	if req.Engine != "" && req.Engine != GraniteDoclingEngine {
		return nil, fmt.Errorf("%w: request names %q, this backend is %s", ErrUnknownEngine, req.Engine, GraniteDoclingEngine)
	}
	if !a.Accepts(ct) {
		return nil, fmt.Errorf("%w: %s does not accept %s", ErrUnsupportedContentType, GraniteDoclingEngine, ct)
	}
	ctx, cancel := withDefaultDeadline(ctx)
	defer cancel()

	maxTokens := req.Options.MaxTokens
	if maxTokens == 0 || maxTokens > GraniteDoclingMaxTokens {
		maxTokens = GraniteDoclingMaxTokens
	}
	body, err := json.Marshal(doclingChatRequest{
		Model:       a.model,
		Messages:    imagePromptMessage(ct, req.Data, a.prompt),
		MaxTokens:   maxTokens,
		Temperature: 0,
		// DocLang's location tokens are special tokens: they must survive
		// decoding.
		SkipSpecialToken: false,
	})
	if err != nil {
		return nil, err
	}
	reply, err := postChat(ctx, a.client, a.baseURL, GraniteDoclingEngine, body)
	if err != nil {
		return nil, err
	}

	w, h := pageSize(req.Data, ct)
	resp := &Response{
		Page:   PageMeta{Number: req.Options.PageNumber, ContentType: ct, WidthPx: w, HeightPx: h, InputBytes: len(req.Data)},
		Engine: GraniteDoclingEngine,
		Model:  a.model,
		Format: engine.OutputDocLang,
		Blocks: []Block{},
	}
	if reply.Model != "" {
		resp.Model = reply.Model
	}
	if e, ok := engine.Default().Lookup(GraniteDoclingEngine); ok {
		resp.Format = e.Spec().OutputFormat
	}

	truncated := reply.FinishReason == "length"
	parsed := parseDocLang(reply.Content, docLangOptions{Resolution: a.resolution, Truncated: truncated})
	if parsed.overflow {
		return nil, fmt.Errorf("%w: more than %d blocks", ErrOutputTooLarge, MaxBlocks)
	}
	if len(parsed.markdown) > MaxOutputBytes {
		return nil, fmt.Errorf("%w: markdown %d bytes", ErrOutputTooLarge, len(parsed.markdown))
	}
	if parsed.blocks != nil {
		resp.Blocks = parsed.blocks
	}
	resp.Markdown = parsed.markdown
	for _, reason := range parsed.reasons() {
		resp.degrade(reason)
	}
	switch {
	case parsed.plainText:
		resp.degrade(ReasonNotNative)
		resp.degrade(ReasonNoGeometry)
	case len(resp.Blocks) > 0 && !parsed.sawGeometry:
		resp.degrade(ReasonNoGeometry)
	}
	if truncated {
		resp.degrade(ReasonTruncated)
	}
	return resp, nil
}
