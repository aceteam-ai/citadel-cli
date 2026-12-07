package docparse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/services"
)

func newGranite(t *testing.T, f *fakeEngine) *GraniteDocling {
	t.Helper()
	a, err := NewGraniteDocling(GraniteDoclingConfig{BaseURL: f.URL})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func parseGranite(t *testing.T, a *GraniteDocling, data []byte, ct string) *Response {
	t.Helper()
	resp, err := a.Parse(context.Background(), Request{Data: data, ContentType: ct})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return resp
}

const dlSample = "<doclang><title><loc_50><loc_30><loc_450><loc_60>Hello</title>" +
	"<text><loc_50><loc_100><loc_450><loc_160>World.</text></doclang><end_of_utterance>"

func TestGraniteRequestShape(t *testing.T) {
	f := newFakeEngine(t, dlSample, "stop")
	img := pngBytes(t, 40, 30)
	parseGranite(t, newGranite(t, f), img, ContentTypePNG)

	if f.gotPath != "/v1/chat/completions" {
		t.Errorf("path = %q", f.gotPath)
	}
	var body struct {
		Model       string   `json:"model"`
		MaxTokens   int      `json:"max_tokens"`
		Temp        *float64 `json:"temperature"`
		SkipSpecial *bool    `json:"skip_special_tokens"`
		Messages    []struct {
			Role    string `json:"role"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL *struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(f.gotBody, &body); err != nil {
		t.Fatal(err)
	}
	if body.Model != "ibm-granite/granite-docling-v2-2b" {
		t.Errorf("model = %q, want the registry default", body.Model)
	}
	if body.MaxTokens != GraniteDoclingMaxTokens || body.Temp == nil || *body.Temp != 0 {
		t.Errorf("max_tokens=%d temperature=%v", body.MaxTokens, body.Temp)
	}
	if body.SkipSpecial == nil || *body.SkipSpecial {
		t.Errorf("skip_special_tokens must be sent as false: %v", body.SkipSpecial)
	}
	if len(body.Messages) != 1 || body.Messages[0].Role != "user" || len(body.Messages[0].Content) != 2 {
		t.Fatalf("messages = %+v", body.Messages)
	}
	parts := body.Messages[0].Content
	if parts[0].Type != "image_url" || parts[0].ImageURL == nil || !strings.HasPrefix(parts[0].ImageURL.URL, "data:image/png;base64,") {
		t.Errorf("first part = %+v, want the page image", parts[0])
	}
	if parts[1].Type != "text" || parts[1].Text != "<doclang>" {
		t.Errorf("second part = %+v, want the literal <doclang> prompt", parts[1])
	}
}

func TestGraniteMapsDocLangToContract(t *testing.T) {
	f := newFakeEngine(t, dlSample, "stop")
	resp := parseGranite(t, newGranite(t, f), pngBytes(t, 40, 30), ContentTypePNG)

	if resp.Engine != "granite-docling" || resp.Model != "served-model" || resp.Format != engine.OutputDocLang {
		t.Errorf("provenance = %s/%s/%s", resp.Engine, resp.Model, resp.Format)
	}
	want := []Block{
		{Type: BlockTitle, Box: &Box{100, 60, 900, 120}, Text: "Hello"},
		{Type: BlockText, Box: &Box{100, 200, 900, 320}, Text: "World."},
	}
	if !reflect.DeepEqual(resp.Blocks, want) {
		t.Errorf("blocks = %+v, want %+v", resp.Blocks, want)
	}
	if resp.Markdown != "# Hello\n\nWorld." || resp.Degraded {
		t.Errorf("markdown=%q degraded=%v %v", resp.Markdown, resp.Degraded, resp.DegradedReasons)
	}
	if resp.Page.WidthPx != 40 || resp.Page.HeightPx != 30 {
		t.Errorf("page = %+v", resp.Page)
	}
	if strings.Contains(resp.Markdown, "end_of_utterance") {
		t.Error("end-of-turn token leaked")
	}
}

// DocLang's location tokens are page-relative, so geometry does not need the
// page size the way Unlimited-OCR's pixel boxes do.
func TestGraniteKeepsGeometryForAnUnmeasurablePage(t *testing.T) {
	f := newFakeEngine(t, dlSample, "stop")
	resp := parseGranite(t, newGranite(t, f), webpBytes(), ContentTypeWebP)
	if resp.Page.WidthPx != 0 || resp.Blocks[0].Box == nil || resp.Degraded {
		t.Errorf("resp = %+v", resp)
	}
}

func TestGraniteModelOptionAndResolution(t *testing.T) {
	f := newFakeEngine(t, "<text><loc_100><loc_100><loc_200><loc_200>x</text>", "stop")
	a, err := NewGraniteDocling(GraniteDoclingConfig{BaseURL: f.URL, Model: engine.GraniteDoclingModel500M, LocationResolution: 1000})
	if err != nil {
		t.Fatal(err)
	}
	resp := parseGranite(t, a, pngBytes(t, 10, 10), ContentTypePNG)
	if !strings.Contains(string(f.gotBody), `"model":"`+engine.GraniteDoclingModel500M+`"`) {
		t.Errorf("request did not carry the 500m model: %s", f.gotBody)
	}
	if *resp.Blocks[0].Box != (Box{100, 100, 200, 200}) {
		t.Errorf("box = %+v, want a 1000-grid mapping", resp.Blocks[0].Box)
	}
	if _, err := NewGraniteDocling(GraniteDoclingConfig{LocationResolution: -1}); err == nil {
		t.Error("negative resolution accepted")
	}
}

func TestGraniteDegradedReasons(t *testing.T) {
	img := pngBytes(t, 10, 10)
	cases := []struct {
		name, content, finish string
		reasons               []string
	}{
		{"unknown tags", "<text><loc_1><loc_1><loc_2><loc_2>a</text><gizmo>b</gizmo>", "stop", []string{ReasonUnknownTags}},
		{"malformed", "<text><loc_1><loc_1><loc_2><loc_2>a</nope>", "stop", []string{ReasonMalformedMarkup}},
		{"bad geometry", "<text><loc_1><loc_1><loc_2>a</text>", "stop", []string{ReasonBadGeometry, ReasonNoGeometry}},
		{"no geometry", "<text>a</text>", "stop", []string{ReasonNoGeometry}},
		{"plain text", "just words", "stop", []string{ReasonNotNative, ReasonNoGeometry}},
		{"truncated", "<text><loc_1><loc_1><loc_2><loc_2>cut", "length", []string{ReasonTruncated}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeEngine(t, c.content, c.finish)
			resp := parseGranite(t, newGranite(t, f), img, ContentTypePNG)
			if !resp.Degraded || !reflect.DeepEqual(resp.DegradedReasons, c.reasons) {
				t.Errorf("degraded=%v reasons=%v, want %v", resp.Degraded, resp.DegradedReasons, c.reasons)
			}
		})
	}
	// A blank page is not degraded.
	f := newFakeEngine(t, "<end_of_utterance>", "stop")
	if resp := parseGranite(t, newGranite(t, f), img, ContentTypePNG); resp.Degraded || resp.Blocks == nil || len(resp.Blocks) != 0 {
		t.Errorf("blank page = %+v", resp)
	}
}

func TestGraniteOutputBounds(t *testing.T) {
	img := pngBytes(t, 10, 10)
	f := newFakeEngine(t, strings.Repeat("<text>x</text>", MaxBlocks+5), "stop")
	if _, err := newGranite(t, f).Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG}); !errors.Is(err, ErrOutputTooLarge) {
		t.Errorf("too many blocks err = %v", err)
	}
	f = newFakeEngine(t, "<text>"+strings.Repeat("y", MaxOutputBytes)+"</text>", "stop")
	if _, err := newGranite(t, f).Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG}); !errors.Is(err, ErrOutputTooLarge) {
		t.Errorf("oversized completion err = %v", err)
	}
}

func TestGraniteRefusals(t *testing.T) {
	f := newFakeEngine(t, dlSample, "stop")
	a := newGranite(t, f)
	if _, err := a.Parse(context.Background(), Request{Data: pdfBytes(), ContentType: ContentTypePDF}); !errors.Is(err, ErrUnsupportedContentType) {
		t.Errorf("pdf err = %v", err)
	}
	if _, err := a.Parse(context.Background(), Request{Data: pngBytes(t, 4, 4), ContentType: ContentTypePNG, Engine: "unlimited-ocr"}); !errors.Is(err, ErrUnknownEngine) {
		t.Errorf("foreign engine err = %v", err)
	}
	if _, err := NewGraniteDocling(GraniteDoclingConfig{BaseURL: "ftp://x"}); err == nil {
		t.Error("bad base URL accepted")
	}
}

func TestGraniteUpstreamFailures(t *testing.T) {
	img := pngBytes(t, 4, 4)
	f := newFakeEngine(t, "", "")
	f.reply = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("SECRET PAGE CONTENT"))
	}
	_, err := newGranite(t, f).Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG})
	if !errors.Is(err, ErrBadUpstream) || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "granite-docling") {
		t.Fatalf("err = %v", err)
	}
}

// Slice-1 follow-up: redirect refusal holds for a caller-supplied client too,
// for both adapters, and does not change the caller's client.
func TestCallerSuppliedClientStillRefusesRedirects(t *testing.T) {
	var followed atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}]}`))
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/v1/chat/completions", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	img := pngBytes(t, 4, 4)
	caller := &http.Client{} // default policy: follows redirects
	for name, build := range map[string]func() (Backend, error){
		"granite-docling": func() (Backend, error) {
			return NewGraniteDocling(GraniteDoclingConfig{BaseURL: redirector.URL, HTTPClient: caller})
		},
		"unlimited-ocr": func() (Backend, error) {
			return NewUnlimitedOCR(UnlimitedOCRConfig{BaseURL: redirector.URL, HTTPClient: caller})
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, err := build()
			if err != nil {
				t.Fatal(err)
			}
			_, err = b.Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG})
			if !errors.Is(err, ErrBadUpstream) {
				t.Fatalf("err = %v, want the redirect refused as a bad upstream", err)
			}
			if followed.Load() != 0 {
				t.Fatal("the redirect was followed")
			}
		})
	}
	if caller.CheckRedirect != nil {
		t.Error("the caller's client was modified")
	}
}

func TestGraniteHonorsCallerDeadline(t *testing.T) {
	f := newFakeEngine(t, "", "")
	release := make(chan struct{})
	f.reply = func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := newGranite(t, f).Parse(ctx, Request{Data: pngBytes(t, 4, 4), ContentType: ContentTypePNG})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want a deadline error", err)
	}
}

// Both document-parse engines behind one Set: either can be named, and the
// response shape is identical.
func TestSetRoutesBetweenGraniteAndUnlimitedOCR(t *testing.T) {
	granite := newFakeEngine(t, dlSample, "stop")
	ocr := newFakeEngine(t, "<|det|>text [0, 0, 5, 5]<|/det|>ok", "stop")
	s := NewSet(nil)
	if err := s.Register(newGranite(t, granite)); err != nil {
		t.Fatal(err)
	}
	if err := s.Register(newAdapter(t, ocr)); err != nil {
		t.Fatal(err)
	}
	img := pngBytes(t, 10, 10)
	if _, err := s.Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG}); !errors.Is(err, ErrEngineRequired) {
		t.Errorf("no engine named err = %v", err)
	}
	for _, name := range []string{"granite-docling", "unlimited-ocr"} {
		resp, err := s.Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG, Engine: name})
		if err != nil || resp.Engine != name || len(resp.Blocks) == 0 || resp.Blocks[0].Box == nil {
			t.Errorf("%s: resp=%+v err=%v", name, resp, err)
		}
		raw, _ := json.Marshal(resp)
		for _, k := range []string{`"markdown"`, `"blocks"`, `"page"`, `"engine"`, `"model"`, `"format"`, `"degraded"`} {
			if !strings.Contains(string(raw), k) {
				t.Errorf("%s JSON missing %s", name, k)
			}
		}
	}
	if got := s.Engines(); !reflect.DeepEqual(got, []string{"granite-docling", "unlimited-ocr"}) {
		t.Errorf("Engines() = %v", got)
	}
}

// The page scripts/granite-docling-smoke.sh sends is a valid contract input.
func TestSmokeSamplePageIsAValidRequest(t *testing.T) {
	data, err := os.ReadFile("../../scripts/testdata/granite-docling-sample-page.png")
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Data: data, ContentType: ContentTypePNG}
	if _, err := req.Validate(); err != nil {
		t.Fatalf("sample page is not a valid request: %v", err)
	}
	if len(data) > 64<<10 {
		t.Errorf("sample page is %d bytes; keep it small", len(data))
	}
	if w, h := pageSize(data, ContentTypePNG); w < 100 || h < 100 {
		t.Errorf("page size = %dx%d", w, h)
	}
}

func TestGraniteMaxTokensDefaultAndCeiling(t *testing.T) {
	img := pngBytes(t, 8, 8)
	for _, c := range []struct{ asked, want int }{
		{0, GraniteDoclingMaxTokens},
		{100, 100},
		{GraniteDoclingMaxTokens, GraniteDoclingMaxTokens},
		{MaxTokensCeiling, GraniteDoclingMaxTokens}, // the contract allows it; this engine's context does not
	} {
		f := newFakeEngine(t, dlSample, "stop")
		if _, err := newGranite(t, f).Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG, Options: Options{MaxTokens: c.asked}}); err != nil {
			t.Fatal(err)
		}
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		if err := json.Unmarshal(f.gotBody, &body); err != nil || body.MaxTokens != c.want {
			t.Errorf("asked %d: sent %d (%v), want %d", c.asked, body.MaxTokens, err, c.want)
		}
	}
}

// vLLM rejects prompt tokens + max_tokens beyond the served context, so the
// compose default context must leave at least as much room for the page as the
// output allowance takes. The page image is the other half of the budget.
func TestGraniteDoclingMaxTokensFitComposeContext(t *testing.T) {
	m := regexp.MustCompile(`GRANITE_DOCLING_MAX_MODEL_LEN:-([0-9]+)`).FindStringSubmatch(services.GraniteDoclingCompose)
	if m == nil {
		t.Fatal("compose has no GRANITE_DOCLING_MAX_MODEL_LEN default")
	}
	ctxLen, _ := strconv.Atoi(m[1])
	if ctxLen < 2*GraniteDoclingMaxTokens {
		t.Errorf("compose context %d leaves under half for the page image beside a %d-token answer; lower GraniteDoclingMaxTokens or raise the compose default", ctxLen, GraniteDoclingMaxTokens)
	}
}

// The smoke script must send what the adapter sends by default, or it would
// pass on a request the adapter never makes.
func TestSmokeScriptSendsTheAdapterDefaultMaxTokens(t *testing.T) {
	data, err := os.ReadFile("../../scripts/granite-docling-smoke.sh")
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`"max_tokens":%d`, GraniteDoclingMaxTokens)
	if !strings.Contains(string(data), want) {
		t.Errorf("scripts/granite-docling-smoke.sh does not send %s", want)
	}
	if !strings.Contains(string(data), `"text":"`+DefaultGraniteDoclingPrompt+`"`) {
		t.Errorf("smoke script does not send the %s prompt", DefaultGraniteDoclingPrompt)
	}
}

// LocationResolution is config, never model output, but it feeds int64 box
// arithmetic: an absurd value is refused at construction.
func TestNewGraniteDoclingBoundsLocationResolution(t *testing.T) {
	for _, ok := range []int{0, 1, 500, 1000, MaxLocationResolution} {
		if _, err := NewGraniteDocling(GraniteDoclingConfig{LocationResolution: ok}); err != nil {
			t.Errorf("resolution %d refused: %v", ok, err)
		}
	}
	for _, bad := range []int{-1, MaxLocationResolution + 1, 1 << 40, int(^uint(0) >> 1)} {
		if _, err := NewGraniteDocling(GraniteDoclingConfig{LocationResolution: bad}); err == nil {
			t.Errorf("resolution %d accepted", bad)
		}
	}
}

// Only the two Granite Docling sizes may be configured.
func TestNewGraniteDoclingModelAllowlist(t *testing.T) {
	for _, m := range []string{"", engine.GraniteDoclingModel2B, engine.GraniteDoclingModel500M} {
		if _, err := NewGraniteDocling(GraniteDoclingConfig{Model: m}); err != nil {
			t.Errorf("model %q refused: %v", m, err)
		}
	}
	for _, m := range []string{"someone/else-model", "ibm-granite/granite-docling-v2-2b-extra", "IBM-GRANITE/granite-docling-v2-2b"} {
		if _, err := NewGraniteDocling(GraniteDoclingConfig{Model: m}); err == nil {
			t.Errorf("model %q accepted", m)
		}
	}
}
