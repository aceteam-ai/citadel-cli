package docparse

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

// Bounds shared by every backend.
const (
	// MaxInputBytes caps one page image or PDF page.
	MaxInputBytes = 20 << 20
	// MaxOutputBytes caps the Markdown an engine may return, and each block
	// list's total text.
	MaxOutputBytes = 4 << 20
	// MaxBlocks caps the structured block list of one page.
	MaxBlocks = 4096
	// DefaultTimeout bounds a call whose context carries no deadline.
	DefaultTimeout = 5 * time.Minute
	// DefaultMaxTokens and MaxTokensCeiling bound the engine's generation.
	// The ceiling matches the Unlimited-OCR compose's default context length.
	DefaultMaxTokens = 8192
	MaxTokensCeiling = 16384
	// GridSize is the normalized grid block boxes are expressed on: both axes
	// run 0..GridSize regardless of the page's pixel size.
	GridSize = 1000
)

// Supported request content types.
const (
	ContentTypePNG  = "image/png"
	ContentTypeJPEG = "image/jpeg"
	ContentTypeWebP = "image/webp"
	ContentTypePDF  = "application/pdf"
)

var supportedContentTypes = map[string]bool{
	ContentTypePNG: true, ContentTypeJPEG: true, ContentTypeWebP: true, ContentTypePDF: true,
}

// Errors returned by Validate, Set and the adapters. Match with errors.Is.
var (
	ErrEmptyInput             = errors.New("docparse: empty input")
	ErrInputTooLarge          = errors.New("docparse: input too large")
	ErrUnsupportedContentType = errors.New("docparse: unsupported content type")
	ErrContentTypeMismatch    = errors.New("docparse: input bytes do not match the declared content type")
	ErrInvalidOptions         = errors.New("docparse: invalid options")
	ErrUnknownEngine          = errors.New("docparse: not a document_parse engine")
	ErrEngineNotInstalled     = errors.New("docparse: document_parse engine has no backend on this node")
	ErrDefaultNotInstalled    = errors.New("docparse: the node's default document_parse engine is not installed")
	ErrEngineRequired         = errors.New("docparse: several backends available, name an engine")
	ErrNoBackend              = errors.New("docparse: no document_parse backend")
	ErrOutputTooLarge         = errors.New("docparse: engine output too large")
	ErrBadUpstream            = errors.New("docparse: unusable engine response")
)

// Options are the per-request knobs. The zero value is valid.
type Options struct {
	// MaxTokens bounds the engine's generation; 0 means DefaultMaxTokens.
	MaxTokens int
	// PageNumber is the 1-based page the bytes came from, echoed in
	// Response.Page.Number. 0 means unspecified.
	PageNumber int
}

// Request is one page to parse.
type Request struct {
	// Data is the page image or PDF page.
	Data []byte
	// ContentType is the media type of Data, one of the ContentType*
	// constants. Parameters (";charset=...") are ignored.
	ContentType string
	// Engine optionally names the document-parse engine; empty lets the Set
	// choose. It is validated against the engine registry.
	Engine  string
	Options Options
}

// BlockType is the closed set of block kinds. An engine's own kinds that do
// not map are BlockOther.
type BlockType string

const (
	BlockTitle   BlockType = "title"
	BlockText    BlockType = "text"
	BlockTable   BlockType = "table"
	BlockFigure  BlockType = "figure"
	BlockFormula BlockType = "formula"
	BlockOther   BlockType = "other"
)

// BlockTypes returns every valid BlockType in a stable order.
func BlockTypes() []BlockType {
	return []BlockType{BlockTitle, BlockText, BlockTable, BlockFigure, BlockFormula, BlockOther}
}

// Box is a bounding box on the GridSize x GridSize normalized grid, origin at
// the top left, with X0 <= X1 and Y0 <= Y1.
type Box struct {
	X0 int `json:"x0"`
	Y0 int `json:"y0"`
	X1 int `json:"x1"`
	Y1 int `json:"y1"`
}

// Block is one structured region of the page. Box is nil when the engine gave
// no usable geometry. Text for a table block is the engine's table markup.
type Block struct {
	Type BlockType `json:"type"`
	Box  *Box      `json:"box,omitempty"`
	Text string    `json:"text"`
}

// PageMeta describes the input page. WidthPx and HeightPx are 0 when the
// bytes could not be measured (WebP, PDF).
type PageMeta struct {
	Number      int    `json:"number,omitempty"`
	ContentType string `json:"content_type"`
	WidthPx     int    `json:"width_px,omitempty"`
	HeightPx    int    `json:"height_px,omitempty"`
	InputBytes  int    `json:"input_bytes"`
}

// Degraded reasons.
const (
	// ReasonNoGeometry: the engine gave no block geometry, so blocks are
	// coarse paragraphs without boxes.
	ReasonNoGeometry = "no_geometry"
	// ReasonTruncated: the engine stopped at its token limit, so the page is
	// incomplete.
	ReasonTruncated = "output_truncated"
	// ReasonBadGeometry: some geometry the engine gave could not be used
	// (unreadable or out-of-range coordinates, or the wrong number of corner
	// values), so the affected blocks have no box or a clamped one.
	ReasonBadGeometry = "bad_geometry"
	// ReasonUnknownTags: the engine's output used markup tags this adapter does
	// not know. Their text is kept as ordinary text.
	ReasonUnknownTags = "unknown_tags"
	// ReasonMalformedMarkup: the engine's markup was not well formed (unclosed
	// or stray tags, nesting beyond the parser's bound). What could be read was
	// kept.
	ReasonMalformedMarkup = "malformed_markup"
	// ReasonNotNative: the engine returned text with none of its native markup,
	// so the page is coarse paragraphs.
	ReasonNotNative = "not_native_format"
)

// Response is the engine-independent result for one page.
type Response struct {
	Markdown string   `json:"markdown"`
	Blocks   []Block  `json:"blocks"`
	Page     PageMeta `json:"page"`
	// Engine and Model identify what produced the result.
	Engine string `json:"engine"`
	Model  string `json:"model"`
	// Format is the engine's native output format, before adaptation.
	Format engine.OutputFormat `json:"format"`
	// Degraded is true when the result is less complete than the contract
	// allows; DegradedReasons says why.
	Degraded        bool     `json:"degraded"`
	DegradedReasons []string `json:"degraded_reasons,omitempty"`
}

// normalizeContentType lower-cases the media type and drops parameters.
func normalizeContentType(ct string) string {
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	return strings.ToLower(strings.TrimSpace(ct))
}

// Validate checks the request against the contract's bounds and returns the
// normalized content type. It does not look at Engine.
func (r Request) Validate() (string, error) {
	if len(r.Data) == 0 {
		return "", ErrEmptyInput
	}
	if len(r.Data) > MaxInputBytes {
		return "", fmt.Errorf("%w: %d bytes, limit %d", ErrInputTooLarge, len(r.Data), MaxInputBytes)
	}
	ct := normalizeContentType(r.ContentType)
	if !supportedContentTypes[ct] {
		return "", fmt.Errorf("%w: %q", ErrUnsupportedContentType, r.ContentType)
	}
	// The declared type must match the bytes, so a caller cannot hand an
	// engine something other than what it was told it is parsing.
	if sniffed := normalizeContentType(http.DetectContentType(r.Data)); sniffed != ct {
		return "", fmt.Errorf("%w: declared %s, bytes look like %s", ErrContentTypeMismatch, ct, sniffed)
	}
	if r.Options.MaxTokens < 0 || r.Options.MaxTokens > MaxTokensCeiling {
		return "", fmt.Errorf("%w: max_tokens %d outside 0..%d", ErrInvalidOptions, r.Options.MaxTokens, MaxTokensCeiling)
	}
	if r.Options.PageNumber < 0 {
		return "", fmt.Errorf("%w: negative page number", ErrInvalidOptions)
	}
	return ct, nil
}
