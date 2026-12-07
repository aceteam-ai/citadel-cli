package docparse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // register decoders for page measurement
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/services"
)

// UnlimitedOCREngine is the registry name this adapter serves.
const UnlimitedOCREngine = "unlimited-ocr"

// DefaultUnlimitedOCRPrompt is Baidu's published recipe prompt
// (docs/ocr-extraction-pipeline.md).
const DefaultUnlimitedOCRPrompt = "<image>document parsing."

// UnlimitedOCRConfig configures the adapter. Every field is optional.
type UnlimitedOCRConfig struct {
	// BaseURL is the engine's OpenAI-compatible root, e.g.
	// http://127.0.0.1:8213. Default: the citadel-owned loopback host port.
	BaseURL string
	// Model is the served model id sent as "model". Default: the registry's
	// default model for unlimited-ocr.
	Model string
	// Prompt overrides DefaultUnlimitedOCRPrompt.
	Prompt string
	// HTTPClient is used for the call. Default: a client that refuses
	// redirects. Its Timeout is not relied on; the context carries the
	// deadline.
	HTTPClient *http.Client
}

// UnlimitedOCR adapts the unlimited-ocr engine (vLLM, OpenAI chat with a
// base64 image_url) into the docparse contract.
//
// Mapping. The engine returns text with optional inline region markers
// (<|det|>TYPE [x1, y1, x2, y2]<|/det|>CONTENT). With markers, each region is
// one Block whose pixel box is scaled onto the 0..GridSize grid using the
// decoded page size, and Markdown is rendered from the blocks. Without
// markers, or when the page size is unknown (WebP) so boxes cannot be
// normalized, blocks are coarse paragraphs without geometry and the response
// is Degraded with ReasonNoGeometry. A completion that stopped at its token
// limit is Degraded with ReasonTruncated. PDF input is not accepted: this
// engine takes images only, so a caller renders the page first.
type UnlimitedOCR struct {
	baseURL string
	model   string
	prompt  string
	client  *http.Client
}

var _ Backend = (*UnlimitedOCR)(nil)

// NewUnlimitedOCR builds the adapter.
func NewUnlimitedOCR(cfg UnlimitedOCRConfig) (*UnlimitedOCR, error) {
	base := cfg.BaseURL
	if base == "" {
		base = fmt.Sprintf("http://127.0.0.1:%d", services.UnlimitedOCRHostPort)
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("docparse: invalid unlimited-ocr base URL %q", base)
	}
	model := cfg.Model
	if model == "" {
		if e, ok := engine.Default().Lookup(UnlimitedOCREngine); ok && e.Spec().DefaultModel != nil {
			model = *e.Spec().DefaultModel
		}
	}
	if model == "" {
		return nil, errors.New("docparse: no model for unlimited-ocr")
	}
	prompt := cfg.Prompt
	if prompt == "" {
		prompt = DefaultUnlimitedOCRPrompt
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
	}
	return &UnlimitedOCR{baseURL: strings.TrimRight(base, "/"), model: model, prompt: prompt, client: client}, nil
}

// Engine implements Backend.
func (a *UnlimitedOCR) Engine() string { return UnlimitedOCREngine }

// Accepts implements Backend: images only.
func (a *UnlimitedOCR) Accepts(contentType string) bool {
	switch normalizeContentType(contentType) {
	case ContentTypePNG, ContentTypeJPEG, ContentTypeWebP:
		return true
	}
	return false
}

type ocrChatRequest struct {
	Model            string       `json:"model"`
	Messages         []ocrMessage `json:"messages"`
	MaxTokens        int          `json:"max_tokens"`
	Temperature      float64      `json:"temperature"`
	SkipSpecialToken bool         `json:"skip_special_tokens"`
	VLLMXArgs        ocrXArgs     `json:"vllm_xargs"`
}

type ocrMessage struct {
	Role    string    `json:"role"`
	Content []ocrPart `json:"content"`
}

type ocrPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ocrImage `json:"image_url,omitempty"`
}

type ocrImage struct {
	URL string `json:"url"`
}

type ocrXArgs struct {
	NgramSize  int `json:"ngram_size"`
	WindowSize int `json:"window_size"`
}

type ocrChatResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

// Parse implements Backend.
func (a *UnlimitedOCR) Parse(ctx context.Context, req Request) (*Response, error) {
	ct, err := req.Validate()
	if err != nil {
		return nil, err
	}
	if req.Engine != "" && req.Engine != UnlimitedOCREngine {
		return nil, fmt.Errorf("%w: request names %q, this backend is %s", ErrUnknownEngine, req.Engine, UnlimitedOCREngine)
	}
	if !a.Accepts(ct) {
		return nil, fmt.Errorf("%w: %s does not accept %s", ErrUnsupportedContentType, UnlimitedOCREngine, ct)
	}
	ctx, cancel := withDefaultDeadline(ctx)
	defer cancel()

	maxTokens := req.Options.MaxTokens
	if maxTokens == 0 {
		maxTokens = DefaultMaxTokens
	}
	body, err := json.Marshal(ocrChatRequest{
		Model: a.model,
		Messages: []ocrMessage{{Role: "user", Content: []ocrPart{
			{Type: "image_url", ImageURL: &ocrImage{URL: "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(req.Data)}},
			{Type: "text", Text: a.prompt},
		}}},
		MaxTokens: maxTokens,
		// Baidu's recipe: greedy decoding, special tokens kept (the region
		// markers are special tokens) and the n-gram guard parameters.
		Temperature:      0,
		SkipSpecialToken: false,
		VLLMXArgs:        ocrXArgs{NgramSize: 35, WindowSize: 128},
	})
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpResp, err := a.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("docparse: unlimited-ocr request: %w", err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode != http.StatusOK {
		// The upstream body is not echoed: it can carry page content.
		return nil, fmt.Errorf("%w: unlimited-ocr returned HTTP %d", ErrBadUpstream, httpResp.StatusCode)
	}
	// JSON escaping can inflate text, so the wire cap is twice the content cap.
	const wireCap = 2 * MaxOutputBytes
	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, wireCap+1))
	if err != nil {
		return nil, fmt.Errorf("docparse: reading unlimited-ocr response: %w", err)
	}
	if len(raw) > wireCap {
		return nil, fmt.Errorf("%w: response over %d bytes", ErrOutputTooLarge, wireCap)
	}
	var parsed ocrChatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%w: undecodable unlimited-ocr response", ErrBadUpstream)
	}
	if len(parsed.Choices) == 0 {
		return nil, fmt.Errorf("%w: no choices", ErrBadUpstream)
	}
	content := parsed.Choices[0].Message.Content
	if len(content) > MaxOutputBytes {
		return nil, fmt.Errorf("%w: completion %d bytes", ErrOutputTooLarge, len(content))
	}

	w, h := pageSize(req.Data, ct)
	resp := &Response{
		Page:   PageMeta{Number: req.Options.PageNumber, ContentType: ct, WidthPx: w, HeightPx: h, InputBytes: len(req.Data)},
		Engine: UnlimitedOCREngine,
		Model:  a.model,
		Format: engine.OutputMarkdown,
		Blocks: []Block{},
	}
	if parsed.Model != "" {
		resp.Model = parsed.Model
	}
	if e, ok := engine.Default().Lookup(UnlimitedOCREngine); ok {
		resp.Format = e.Spec().OutputFormat
	}

	blocks, hasRegions, sawGeometry := parseRegions(content, w, h)
	switch {
	case hasRegions:
		resp.Blocks = blocks
		resp.Markdown = renderMarkdown(blocks)
		if !sawGeometry {
			resp.degrade(ReasonNoGeometry)
		}
	default:
		clean := strings.TrimSpace(stripSpecialTokens(content))
		resp.Markdown = clean
		if cb := coarseBlocks(clean); cb != nil {
			resp.Blocks = cb
		}
		if clean != "" {
			resp.degrade(ReasonNoGeometry)
		}
	}
	if len(resp.Blocks) > MaxBlocks {
		return nil, fmt.Errorf("%w: %d blocks", ErrOutputTooLarge, len(resp.Blocks))
	}
	if parsed.Choices[0].FinishReason == "length" {
		resp.degrade(ReasonTruncated)
	}
	return resp, nil
}

func (r *Response) degrade(reason string) {
	r.Degraded = true
	for _, existing := range r.DegradedReasons {
		if existing == reason {
			return
		}
	}
	r.DegradedReasons = append(r.DegradedReasons, reason)
}

// pageSize decodes only the image header; 0,0 when unmeasurable.
func pageSize(data []byte, contentType string) (int, int) {
	if contentType != ContentTypePNG && contentType != ContentTypeJPEG {
		return 0, 0
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0
	}
	return cfg.Width, cfg.Height
}
