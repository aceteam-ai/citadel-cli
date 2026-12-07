package docparse

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
)

func pngBytes(t testing.TB, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// webpBytes is a minimal RIFF/WEBP header; enough for content sniffing.
func webpBytes() []byte {
	return append([]byte("RIFF\x1a\x00\x00\x00WEBPVP8 "), make([]byte, 32)...)
}

func pdfBytes() []byte { return []byte("%PDF-1.4\n%fake\n") }

// fakeEngine is an httptest stand-in for the unlimited-ocr vLLM server.
type fakeEngine struct {
	*httptest.Server
	mu      sync.Mutex
	gotBody []byte
	gotPath string
	reply   func(w http.ResponseWriter, r *http.Request)
}

func newFakeEngine(t *testing.T, content, finish string) *fakeEngine {
	t.Helper()
	f := &fakeEngine{}
	f.reply = func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "served-model",
			"choices": []map[string]any{{
				"message":       map[string]any{"content": content},
				"finish_reason": finish,
			}},
		})
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.gotPath = r.URL.Path
		f.gotBody, _ = readAll(r)
		f.mu.Unlock()
		f.reply(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func readAll(r *http.Request) ([]byte, error) {
	var b bytes.Buffer
	_, err := b.ReadFrom(r.Body)
	return b.Bytes(), err
}

func newAdapter(t *testing.T, f *fakeEngine) *UnlimitedOCR {
	t.Helper()
	a, err := NewUnlimitedOCR(UnlimitedOCRConfig{BaseURL: f.URL})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func parse(t *testing.T, a *UnlimitedOCR, data []byte, ct string) *Response {
	t.Helper()
	resp, err := a.Parse(context.Background(), Request{Data: data, ContentType: ct})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return resp
}

// ---- contract / validation ----

func TestValidateBounds(t *testing.T) {
	good := pngBytes(t, 4, 4)
	cases := []struct {
		name string
		req  Request
		want error
	}{
		{"empty", Request{ContentType: ContentTypePNG}, ErrEmptyInput},
		{"too large", Request{Data: append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, MaxInputBytes)...), ContentType: ContentTypePNG}, ErrInputTooLarge},
		{"unsupported type", Request{Data: good, ContentType: "image/gif"}, ErrUnsupportedContentType},
		{"type mismatch", Request{Data: good, ContentType: ContentTypeJPEG}, ErrContentTypeMismatch},
		{"pdf declared, png bytes", Request{Data: good, ContentType: ContentTypePDF}, ErrContentTypeMismatch},
		{"negative tokens", Request{Data: good, ContentType: ContentTypePNG, Options: Options{MaxTokens: -1}}, ErrInvalidOptions},
		{"tokens over ceiling", Request{Data: good, ContentType: ContentTypePNG, Options: Options{MaxTokens: MaxTokensCeiling + 1}}, ErrInvalidOptions},
		{"negative page", Request{Data: good, ContentType: ContentTypePNG, Options: Options{PageNumber: -1}}, ErrInvalidOptions},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := c.req.Validate(); !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
		})
	}
	// Parameters on the content type are ignored; PDF and WebP bytes sniff.
	for _, r := range []Request{
		{Data: good, ContentType: "IMAGE/PNG; charset=binary"},
		{Data: pdfBytes(), ContentType: ContentTypePDF},
		{Data: webpBytes(), ContentType: ContentTypeWebP},
	} {
		if _, err := r.Validate(); err != nil {
			t.Errorf("Validate(%s) = %v, want nil", r.ContentType, err)
		}
	}
}

func TestBlockTypeSetIsClosed(t *testing.T) {
	want := []BlockType{"title", "text", "table", "figure", "formula", "other"}
	if got := BlockTypes(); !reflect.DeepEqual(got, want) {
		t.Fatalf("BlockTypes() = %v, want %v", got, want)
	}
	valid := map[BlockType]bool{}
	for _, b := range want {
		valid[b] = true
	}
	for _, raw := range []string{"title", "text", "table", "image", "equation", "totally-new-kind", ""} {
		if got := mapBlockType(raw); !valid[got] {
			t.Errorf("mapBlockType(%q) = %q, outside the closed set", raw, got)
		}
	}
	if mapBlockType("totally-new-kind") != BlockOther {
		t.Errorf("unknown engine kind must map to other")
	}
}

// ---- the Unlimited-OCR adapter ----

func TestAdapterRequestShape(t *testing.T) {
	f := newFakeEngine(t, "hello", "stop")
	a := newAdapter(t, f)
	img := pngBytes(t, 10, 10)
	parse(t, a, img, ContentTypePNG)

	if f.gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q", f.gotPath)
	}
	var got struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
		MaxTokens   int     `json:"max_tokens"`
		Temperature float64 `json:"temperature"`
		SkipSpecial *bool   `json:"skip_special_tokens"`
		XArgs       struct {
			Ngram  int `json:"ngram_size"`
			Window int `json:"window_size"`
		} `json:"vllm_xargs"`
	}
	if err := json.Unmarshal(f.gotBody, &got); err != nil {
		t.Fatal(err)
	}
	if got.Model != "baidu/Unlimited-OCR" {
		t.Errorf("model = %q, want the registry default", got.Model)
	}
	if len(got.Messages) != 1 || len(got.Messages[0].Content) != 2 {
		t.Fatalf("messages = %+v", got.Messages)
	}
	want := "data:image/png;base64," + base64.StdEncoding.EncodeToString(img)
	if got.Messages[0].Content[0].ImageURL.URL != want {
		t.Errorf("image_url does not carry the page bytes")
	}
	if got.Messages[0].Content[1].Text != DefaultUnlimitedOCRPrompt {
		t.Errorf("prompt = %q", got.Messages[0].Content[1].Text)
	}
	if got.SkipSpecial == nil || *got.SkipSpecial {
		t.Errorf("skip_special_tokens must be sent as false (region markers are special tokens)")
	}
	if got.MaxTokens != DefaultMaxTokens || got.Temperature != 0 || got.XArgs.Ngram != 35 || got.XArgs.Window != 128 {
		t.Errorf("decoding params = %+v", got)
	}
}

func TestAdapterMaxTokensOptionReachesEngine(t *testing.T) {
	f := newFakeEngine(t, "x", "stop")
	a := newAdapter(t, f)
	_, err := a.Parse(context.Background(), Request{Data: pngBytes(t, 4, 4), ContentType: ContentTypePNG, Options: Options{MaxTokens: 123}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(f.gotBody), `"max_tokens":123`) {
		t.Errorf("body missing max_tokens 123: %s", f.gotBody)
	}
}

func TestAdapterMapsRegionsToNormalizedBlocks(t *testing.T) {
	content := "<|det|>title [0, 0, 100, 20]<|/det|>Invoice 42\n" +
		"<|det|>text [50, 40, 200, 80]<|/det|>Pay by Friday.<｜end▁of▁sentence｜>\n" +
		"<|det|>table [200, 100, 0, 50]<|/det|><table><tr><td>1</td></tr></table>\n" +
		"<|det|>sparkles [0, 0, 5000, 5000]<|/det|>weird"
	f := newFakeEngine(t, content, "stop")
	resp := parse(t, newAdapter(t, f), pngBytes(t, 200, 100), ContentTypePNG)

	if resp.Page.WidthPx != 200 || resp.Page.HeightPx != 100 || resp.Page.ContentType != ContentTypePNG {
		t.Errorf("page = %+v", resp.Page)
	}
	if resp.Engine != "unlimited-ocr" || resp.Model != "served-model" || resp.Format != engine.OutputMarkdown {
		t.Errorf("provenance = %s/%s/%s", resp.Engine, resp.Model, resp.Format)
	}
	want := []Block{
		{Type: BlockTitle, Box: &Box{0, 0, 500, 200}, Text: "Invoice 42"},
		{Type: BlockText, Box: &Box{250, 400, 1000, 800}, Text: "Pay by Friday."},
		// reversed corners are put in order
		{Type: BlockTable, Box: &Box{0, 500, 1000, 1000}, Text: "<table><tr><td>1</td></tr></table>"},
		// unknown kind -> other; out-of-page coords clamp to the grid
		{Type: BlockOther, Box: &Box{0, 0, 1000, 1000}, Text: "weird"},
	}
	if !reflect.DeepEqual(resp.Blocks, want) {
		t.Errorf("blocks =\n%+v\nwant\n%+v", resp.Blocks, want)
	}
	if resp.Degraded {
		t.Errorf("full geometry must not be degraded: %v", resp.DegradedReasons)
	}
	wantMD := "# Invoice 42\n\nPay by Friday.\n\n<table><tr><td>1</td></tr></table>\n\nweird"
	if resp.Markdown != wantMD {
		t.Errorf("markdown = %q, want %q", resp.Markdown, wantMD)
	}
	if strings.Contains(resp.Markdown, "end▁of▁sentence") {
		t.Errorf("special token leaked into markdown")
	}
}

func TestAdapterCoarseBlocksWhenNoMarkers(t *testing.T) {
	f := newFakeEngine(t, "# Heading\n\nFirst paragraph\nsecond line.\n\nSecond paragraph.<|im_end|>", "stop")
	resp := parse(t, newAdapter(t, f), pngBytes(t, 20, 20), ContentTypePNG)
	want := []Block{
		{Type: BlockTitle, Text: "Heading"},
		{Type: BlockText, Text: "First paragraph\nsecond line."},
		{Type: BlockText, Text: "Second paragraph."},
	}
	if !reflect.DeepEqual(resp.Blocks, want) {
		t.Errorf("blocks = %+v, want %+v", resp.Blocks, want)
	}
	for _, b := range resp.Blocks {
		if b.Box != nil {
			t.Errorf("coarse block carries a box: %+v", b)
		}
	}
	if !resp.Degraded || !reflect.DeepEqual(resp.DegradedReasons, []string{ReasonNoGeometry}) {
		t.Errorf("degraded = %v %v, want no_geometry", resp.Degraded, resp.DegradedReasons)
	}
	if resp.Markdown != "# Heading\n\nFirst paragraph\nsecond line.\n\nSecond paragraph." {
		t.Errorf("markdown = %q", resp.Markdown)
	}
}

func TestAdapterDropsBoxesWhenPageSizeUnknown(t *testing.T) {
	f := newFakeEngine(t, "<|det|>text [1, 2, 30, 40]<|/det|>hi", "stop")
	resp := parse(t, newAdapter(t, f), webpBytes(), ContentTypeWebP)
	if len(resp.Blocks) != 1 || resp.Blocks[0].Box != nil || resp.Blocks[0].Text != "hi" {
		t.Fatalf("blocks = %+v", resp.Blocks)
	}
	if !resp.Degraded || resp.Page.WidthPx != 0 {
		t.Errorf("want degraded with unknown page size, got %+v", resp)
	}
}

func TestAdapterTruncationIsDegraded(t *testing.T) {
	f := newFakeEngine(t, "<|det|>text [0, 0, 10, 10]<|/det|>cut off mid", "length")
	resp := parse(t, newAdapter(t, f), pngBytes(t, 10, 10), ContentTypePNG)
	if !resp.Degraded || !reflect.DeepEqual(resp.DegradedReasons, []string{ReasonTruncated}) {
		t.Errorf("degraded = %v %v, want output_truncated only", resp.Degraded, resp.DegradedReasons)
	}
}

func TestAdapterBlankPageIsNotDegraded(t *testing.T) {
	f := newFakeEngine(t, "  \n", "stop")
	resp := parse(t, newAdapter(t, f), pngBytes(t, 10, 10), ContentTypePNG)
	if resp.Degraded || resp.Markdown != "" || resp.Blocks == nil || len(resp.Blocks) != 0 {
		t.Errorf("blank page = %+v", resp)
	}
}

func TestAdapterRefusesPDFAndForeignEngine(t *testing.T) {
	f := newFakeEngine(t, "x", "stop")
	a := newAdapter(t, f)
	_, err := a.Parse(context.Background(), Request{Data: pdfBytes(), ContentType: ContentTypePDF})
	if !errors.Is(err, ErrUnsupportedContentType) {
		t.Errorf("pdf err = %v", err)
	}
	_, err = a.Parse(context.Background(), Request{Data: pngBytes(t, 4, 4), ContentType: ContentTypePNG, Engine: "vllm"})
	if !errors.Is(err, ErrUnknownEngine) {
		t.Errorf("foreign engine err = %v", err)
	}
	if f.gotPath != "" {
		t.Errorf("engine was contacted for a refused request")
	}
}

func TestAdapterOutputBounds(t *testing.T) {
	t.Run("oversized completion", func(t *testing.T) {
		f := newFakeEngine(t, strings.Repeat("a", MaxOutputBytes+1), "stop")
		_, err := newAdapter(t, f).Parse(context.Background(), Request{Data: pngBytes(t, 4, 4), ContentType: ContentTypePNG})
		if !errors.Is(err, ErrOutputTooLarge) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("oversized wire response", func(t *testing.T) {
		f := newFakeEngine(t, "", "stop")
		f.reply = func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(bytes.Repeat([]byte(" "), 2*MaxOutputBytes+10))
		}
		_, err := newAdapter(t, f).Parse(context.Background(), Request{Data: pngBytes(t, 4, 4), ContentType: ContentTypePNG})
		if !errors.Is(err, ErrOutputTooLarge) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("too many blocks", func(t *testing.T) {
		content := strings.Repeat("<|det|>text [0, 0, 1, 1]<|/det|>x", MaxBlocks+1)
		f := newFakeEngine(t, content, "stop")
		_, err := newAdapter(t, f).Parse(context.Background(), Request{Data: pngBytes(t, 4, 4), ContentType: ContentTypePNG})
		if !errors.Is(err, ErrOutputTooLarge) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestAdapterUpstreamFailures(t *testing.T) {
	img := pngBytes(t, 4, 4)
	t.Run("http error does not echo the body", func(t *testing.T) {
		f := newFakeEngine(t, "", "")
		f.reply = func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("SECRET PAGE CONTENT"))
		}
		_, err := newAdapter(t, f).Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG})
		if !errors.Is(err, ErrBadUpstream) || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("no choices", func(t *testing.T) {
		f := newFakeEngine(t, "", "")
		f.reply = func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"choices":[]}`)) }
		_, err := newAdapter(t, f).Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG})
		if !errors.Is(err, ErrBadUpstream) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("redirect is refused", func(t *testing.T) {
		f := newFakeEngine(t, "", "")
		f.reply = func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
		}
		_, err := newAdapter(t, f).Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG})
		if !errors.Is(err, ErrBadUpstream) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestAdapterHonorsCallerDeadline(t *testing.T) {
	f := newFakeEngine(t, "", "")
	release := make(chan struct{})
	f.reply = func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := newAdapter(t, f).Parse(ctx, Request{Data: pngBytes(t, 4, 4), ContentType: ContentTypePNG})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("call outlived its deadline")
	}
}

func TestDefaultDeadlineAppliedWhenContextHasNone(t *testing.T) {
	ctx, cancel := withDefaultDeadline(context.Background())
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok {
		t.Fatal("no deadline applied")
	}
	if d := time.Until(dl); d <= 0 || d > DefaultTimeout {
		t.Errorf("deadline in %v, want within (0, %v]", d, DefaultTimeout)
	}
	short, c2 := context.WithTimeout(context.Background(), time.Second)
	defer c2()
	ctx2, cancel2 := withDefaultDeadline(short)
	defer cancel2()
	if dl2, _ := ctx2.Deadline(); time.Until(dl2) > 2*time.Second {
		t.Errorf("caller's shorter deadline was replaced")
	}
}

func TestNewUnlimitedOCRRejectsBadBaseURL(t *testing.T) {
	for _, u := range []string{"ftp://x", "not a url", "http://"} {
		if _, err := NewUnlimitedOCR(UnlimitedOCRConfig{BaseURL: u}); err == nil {
			t.Errorf("BaseURL %q accepted", u)
		}
	}
	a, err := NewUnlimitedOCR(UnlimitedOCRConfig{})
	if err != nil || !strings.HasPrefix(a.baseURL, "http://127.0.0.1:") {
		t.Errorf("default = %v, %v", a, err)
	}
}

// ---- Set ----

type stubBackend struct {
	name string
	got  *Request
	resp *Response
	pdf  bool
}

func (s *stubBackend) Engine() string { return s.name }
func (s *stubBackend) Accepts(ct string) bool {
	return ct != ContentTypePDF || s.pdf
}
func (s *stubBackend) Parse(ctx context.Context, r Request) (*Response, error) {
	s.got = &r
	if s.resp != nil {
		return s.resp, nil
	}
	return &Response{Engine: s.name, Blocks: []Block{}}, nil
}

func TestSetRegisterRequiresDocumentParseRole(t *testing.T) {
	s := NewSet(nil)
	for _, name := range []string{"vllm", "tei", "no-such-engine"} {
		if err := s.Register(&stubBackend{name: name}); !errors.Is(err, ErrUnknownEngine) {
			t.Errorf("Register(%q) = %v, want ErrUnknownEngine", name, err)
		}
	}
	if err := s.Register(&stubBackend{name: "unlimited-ocr"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Register(&stubBackend{name: "unlimited-ocr"}); err == nil {
		t.Errorf("duplicate registration accepted")
	}
	if got := s.Engines(); !reflect.DeepEqual(got, []string{"unlimited-ocr"}) {
		t.Errorf("Engines() = %v", got)
	}
}

func TestSetRoutesAndValidates(t *testing.T) {
	img := pngBytes(t, 4, 4)
	s := NewSet(nil)
	ctx := context.Background()

	if _, err := s.Parse(ctx, Request{Data: img, ContentType: ContentTypePNG}); !errors.Is(err, ErrNoBackend) {
		t.Errorf("no backend err = %v", err)
	}
	b := &stubBackend{name: "unlimited-ocr"}
	if err := s.Register(b); err != nil {
		t.Fatal(err)
	}
	// Sole backend serves an unnamed request.
	if _, err := s.Parse(ctx, Request{Data: img, ContentType: ContentTypePNG}); err != nil {
		t.Errorf("sole backend: %v", err)
	}
	// A named engine must be a document_parse engine in the registry.
	if _, err := s.Parse(ctx, Request{Data: img, ContentType: ContentTypePNG, Engine: "vllm"}); !errors.Is(err, ErrUnknownEngine) {
		t.Errorf("vllm err = %v", err)
	}
	// Validation runs before the backend is touched.
	b.got = nil
	if _, err := s.Parse(ctx, Request{Data: img, ContentType: "text/plain"}); !errors.Is(err, ErrUnsupportedContentType) || b.got != nil {
		t.Errorf("bad content type reached the backend: %v", err)
	}
	// The backend's own Accepts is honored.
	if _, err := s.Parse(ctx, Request{Data: pdfBytes(), ContentType: ContentTypePDF}); !errors.Is(err, ErrUnsupportedContentType) || b.got != nil {
		t.Errorf("pdf reached a backend that refuses it: %v", err)
	}
}

func TestSetCapsBackendOutput(t *testing.T) {
	img := pngBytes(t, 4, 4)
	for name, resp := range map[string]*Response{
		"markdown": {Markdown: strings.Repeat("a", MaxOutputBytes+1)},
		"blocks":   {Blocks: make([]Block, MaxBlocks+1)},
		"text":     {Blocks: []Block{{Text: strings.Repeat("a", MaxOutputBytes/2+1)}, {Text: strings.Repeat("a", MaxOutputBytes/2+1)}}},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewSet(nil)
			_ = s.Register(&stubBackend{name: "unlimited-ocr", resp: resp})
			if _, err := s.Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG}); !errors.Is(err, ErrOutputTooLarge) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestSetAppliesDefaultDeadlineToBackend(t *testing.T) {
	s := NewSet(nil)
	var seen bool
	_ = s.Register(deadlineProbe{&seen})
	if _, err := s.Parse(context.Background(), Request{Data: pngBytes(t, 4, 4), ContentType: ContentTypePNG}); err != nil {
		t.Fatal(err)
	}
	if !seen {
		t.Errorf("backend ran without a deadline")
	}
}

type deadlineProbe struct{ seen *bool }

func (deadlineProbe) Engine() string      { return "unlimited-ocr" }
func (deadlineProbe) Accepts(string) bool { return true }
func (p deadlineProbe) Parse(ctx context.Context, r Request) (*Response, error) {
	_, *p.seen = ctx.Deadline()
	return &Response{Blocks: []Block{}}, nil
}

func TestSetWithRealAdapterEndToEnd(t *testing.T) {
	f := newFakeEngine(t, "<|det|>text [0, 0, 5, 5]<|/det|>ok", "stop")
	s := NewSet(nil)
	if err := s.Register(newAdapter(t, f)); err != nil {
		t.Fatal(err)
	}
	resp, err := s.Parse(context.Background(), Request{Data: pngBytes(t, 10, 10), ContentType: ContentTypePNG, Engine: "unlimited-ocr", Options: Options{PageNumber: 3}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Page.Number != 3 || len(resp.Blocks) != 1 || resp.Blocks[0].Box == nil {
		t.Errorf("resp = %+v", resp)
	}
	// The response is JSON-serializable with stable field names.
	raw, _ := json.Marshal(resp)
	for _, k := range []string{`"markdown"`, `"blocks"`, `"page"`, `"engine"`, `"model"`, `"format"`, `"degraded"`} {
		if !strings.Contains(string(raw), k) {
			t.Errorf("JSON missing %s: %s", k, raw)
		}
	}
}

// twoParsers is a registry with two document_parse engines and one chat
// engine, the shape slice 2 produces.
func twoParsers() *engine.Registry {
	return engine.NewRegistry(
		engine.EngineSpec{Name: "parser-a", Role: engine.RoleDocumentParse, OutputFormat: engine.OutputMarkdown},
		engine.EngineSpec{Name: "parser-b", Role: engine.RoleDocumentParse, OutputFormat: engine.OutputDocLang},
		engine.EngineSpec{Name: "chatty", Role: engine.RoleChat},
	)
}

func TestSetSelectionWithSeveralParsers(t *testing.T) {
	img := pngBytes(t, 4, 4)
	ctx := context.Background()
	s := NewSet(twoParsers())
	a, b := &stubBackend{name: "parser-a"}, &stubBackend{name: "parser-b"}
	if err := s.Register(a); err != nil {
		t.Fatal(err)
	}
	if err := s.Register(&stubBackend{name: "chatty"}); !errors.Is(err, ErrUnknownEngine) {
		t.Errorf("chat engine registered as a parser: %v", err)
	}
	// Only parser-a installed: naming parser-b is a known-but-absent engine.
	if _, err := s.Parse(ctx, Request{Data: img, ContentType: ContentTypePNG, Engine: "parser-b"}); !errors.Is(err, ErrEngineNotInstalled) {
		t.Errorf("absent parser err = %v", err)
	}
	if err := s.Register(b); err != nil {
		t.Fatal(err)
	}
	// Two installed and none named, no default set.
	if _, err := s.Parse(ctx, Request{Data: img, ContentType: ContentTypePNG}); !errors.Is(err, ErrEngineRequired) {
		t.Errorf("ambiguous err = %v", err)
	}
	// Naming either routes to it, and the same request shape works for both.
	for _, c := range []struct {
		name string
		stub *stubBackend
	}{{"parser-a", a}, {"parser-b", b}} {
		c.stub.got = nil
		resp, err := s.Parse(ctx, Request{Data: img, ContentType: ContentTypePNG, Engine: c.name})
		if err != nil || resp.Engine != c.name || c.stub.got == nil {
			t.Errorf("engine %s: resp=%+v err=%v routed=%v", c.name, resp, err, c.stub.got != nil)
		}
	}
	if got := s.Engines(); !reflect.DeepEqual(got, []string{"parser-a", "parser-b"}) {
		t.Errorf("Engines() = %v", got)
	}
}

// TestLoopbackBackendAcceptsAnyLoopbackPort: the benchmark aims at an engine it
// did not start, on a port of the operator's choosing, but never off loopback.
func TestLoopbackBackendAcceptsAnyLoopbackPort(t *testing.T) {
	for _, name := range NodeEngines() {
		for _, ok := range []string{"http://127.0.0.1:41999", "http://127.0.0.1:41999/", "http://[::1]:41999"} {
			if _, err := LoopbackBackend(name, "", ok); err != nil {
				t.Errorf("%s %s: %v", name, ok, err)
			}
		}
		for _, bad := range []string{
			"", "http://localhost:8000", "http://example.com:8000", "https://127.0.0.1:8000",
			"http://10.1.2.3:8000", "http://127.0.0.1", "http://127.0.0.1:0", "http://127.0.0.1:99999",
			"http://127.0.0.1:8000/v1", "http://127.0.0.1:8000?x=1", "http://user@127.0.0.1:8000",
		} {
			if _, err := LoopbackBackend(name, "", bad); err == nil {
				t.Errorf("%s %q must be refused", name, bad)
			}
		}
	}
	if _, err := LoopbackBackend("vllm", "", "http://127.0.0.1:8000"); !errors.Is(err, ErrUnknownEngine) {
		t.Errorf("a non-parse engine must be refused, got %v", err)
	}
	if _, err := LoopbackBackend(GraniteDoclingEngine, "ibm-granite/not-a-size", "http://127.0.0.1:8000"); err == nil {
		t.Error("granite model allowlist must still apply")
	}
}

// TestLoopbackBackendRefusesRedirects: a reply cannot steer the page elsewhere.
func TestLoopbackBackendRefusesRedirects(t *testing.T) {
	var hit bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	b, err := LoopbackBackend(UnlimitedOCREngine, "", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 40))
	if _, err := b.Parse(context.Background(), Request{Data: png, ContentType: ContentTypePNG}); err == nil {
		t.Error("a redirect must fail the call")
	}
	if hit {
		t.Error("the redirect target must not be called")
	}
}

// TestLoopbackBackendClientIsTheGuardedClient pins the client LoopbackBackend
// builds: no proxy, loopback-only dials (checked at connect time), no redirects.
// A plain http.Client in its place would use HTTP_PROXY and dial anywhere.
func TestLoopbackBackendClientIsTheGuardedClient(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("http_proxy", "http://127.0.0.1:9")
	for _, name := range NodeEngines() {
		b, err := LoopbackBackend(name, "", "http://127.0.0.1:41999")
		if err != nil {
			t.Fatal(err)
		}
		var c *http.Client
		switch a := b.(type) {
		case *UnlimitedOCR:
			c = a.client
		case *GraniteDocling:
			c = a.client
		default:
			t.Fatalf("%s: unexpected adapter %T", name, b)
		}
		tr, ok := c.Transport.(*http.Transport)
		if !ok || tr.Proxy != nil {
			t.Errorf("%s: transport must be an http.Transport with no proxy, got %T", name, c.Transport)
			continue
		}
		if c.CheckRedirect == nil {
			t.Errorf("%s: redirects must be refused", name)
		}
		// A dial to a non-loopback address is refused before any connection.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://192.0.2.1:80/", nil)
		_, err = c.Do(req)
		cancel()
		if err == nil || !strings.Contains(err.Error(), errNotLoopback.Error()) {
			t.Errorf("%s: a non-loopback dial must be refused, got %v", name, err)
		}
	}
}
