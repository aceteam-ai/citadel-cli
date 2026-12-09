package docparse

import (
	"context"
	"errors"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/engine"
	"github.com/aceteam-ai/citadel-cli/services"
)

func TestResolveEngineOrder(t *testing.T) {
	reg := twoParsers()
	both := []string{"parser-a", "parser-b"}
	cases := []struct {
		name           string
		requested, def string
		installed      []string
		want           string
		wantErr        error
	}{
		{name: "request beats default", requested: "parser-a", def: "parser-b", installed: both, want: "parser-a"},
		{name: "default when no request", def: "parser-b", installed: both, want: "parser-b"},
		{name: "single installed with no default", installed: []string{"parser-b"}, want: "parser-b"},
		{name: "default beats the single installed", def: "parser-a", installed: []string{"parser-a"}, want: "parser-a"},
		{name: "several, no default, no request", installed: both, wantErr: ErrEngineRequired},
		{name: "nothing installed", wantErr: ErrNoBackend},
		{name: "request not installed", requested: "parser-b", installed: []string{"parser-a"}, wantErr: ErrEngineNotInstalled},
		{name: "request not a parser", requested: "chatty", installed: both, wantErr: ErrUnknownEngine},
		{name: "request unknown", requested: "nope", installed: both, wantErr: ErrUnknownEngine},
		// A stale default is refused, not replaced by the one parser that is
		// installed: that would change the output format unannounced.
		{name: "default not installed", def: "parser-b", installed: []string{"parser-a"}, wantErr: ErrDefaultNotInstalled},
		{name: "default not a parser", def: "chatty", installed: both, wantErr: ErrUnknownEngine},
		// An explicit request still works when the default is stale.
		{name: "request ignores a stale default", requested: "parser-a", def: "parser-b", installed: []string{"parser-a"}, want: "parser-a"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ResolveEngine(reg, c.requested, c.def, c.installed)
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}
				if got != "" {
					t.Fatalf("got %q with an error", got)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

func TestSetUsesTheNodeDefault(t *testing.T) {
	img := pngBytes(t, 4, 4)
	s := NewSet(twoParsers())
	a, b := &stubBackend{name: "parser-a"}, &stubBackend{name: "parser-b"}
	_ = s.Register(a)
	_ = s.Register(b)
	if err := s.SetDefault("chatty"); !errors.Is(err, ErrUnknownEngine) {
		t.Fatalf("SetDefault(chat engine) = %v", err)
	}
	if err := s.SetDefault("parser-b"); err != nil {
		t.Fatal(err)
	}
	resp, err := s.Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG})
	if err != nil || resp.Engine != "parser-b" || b.got == nil || a.got != nil {
		t.Fatalf("default not used: %+v %v", resp, err)
	}
	// A request engine still overrides it.
	resp, err = s.Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG, Engine: "parser-a"})
	if err != nil || resp.Engine != "parser-a" {
		t.Fatalf("override: %+v %v", resp, err)
	}
	// Clearing it restores the ambiguity error.
	if err := s.SetDefault(""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Parse(context.Background(), Request{Data: img, ContentType: ContentTypePNG}); !errors.Is(err, ErrEngineRequired) {
		t.Fatalf("after clearing: %v", err)
	}
}

func TestParseWithAppliesTheSameBounds(t *testing.T) {
	img := pngBytes(t, 4, 4)
	b := &stubBackend{name: "unlimited-ocr"}
	if _, err := ParseWith(context.Background(), b, Request{Data: img, ContentType: ContentTypePNG, Engine: "granite-docling"}); !errors.Is(err, ErrUnknownEngine) {
		t.Errorf("other engine named: %v", err)
	}
	if _, err := ParseWith(context.Background(), b, Request{Data: img, ContentType: ContentTypePDF}); err == nil {
		t.Error("content-type mismatch accepted")
	}
	big := &stubBackend{name: "unlimited-ocr", resp: &Response{Markdown: strings.Repeat("x", MaxOutputBytes+1)}}
	if _, err := ParseWith(context.Background(), big, Request{Data: img, ContentType: ContentTypePNG}); !errors.Is(err, ErrOutputTooLarge) {
		t.Errorf("oversize output: %v", err)
	}
	resp, err := ParseWith(context.Background(), b, Request{Data: img, ContentType: ContentTypePNG, Engine: "unlimited-ocr"})
	if err != nil || resp.Engine != "unlimited-ocr" {
		t.Errorf("ok path: %+v %v", resp, err)
	}
}

// ---- node adapters: loopback only ----

func TestNodeBackendEveryParserHasOne(t *testing.T) {
	var want []string
	for _, e := range engine.Default().WithRole(engine.RoleDocumentParse) {
		want = append(want, e.Name())
	}
	if got := NodeEngines(); !reflect.DeepEqual(got, want) {
		t.Fatalf("NodeEngines = %v, registry document_parse engines = %v", got, want)
	}
	for _, name := range want {
		b, err := NodeBackend(name, "")
		if err != nil || b.Engine() != name {
			t.Errorf("NodeBackend(%s) = %v, %v", name, b, err)
		}
	}
	if _, err := NodeBackend("vllm", ""); !errors.Is(err, ErrUnknownEngine) {
		t.Errorf("chat engine: %v", err)
	}
}

func TestNodeAdaptersDefaultToTheEnginesLoopbackPort(t *testing.T) {
	o, err := NewUnlimitedOCR(UnlimitedOCRConfig{Node: true})
	if err != nil || o.baseURL != "http://127.0.0.1:"+strconv.Itoa(services.UnlimitedOCRHostPort) {
		t.Fatalf("unlimited-ocr: %v, %v", o, err)
	}
	g, err := NewGraniteDocling(GraniteDoclingConfig{Node: true})
	if err != nil || g.baseURL != "http://127.0.0.1:"+strconv.Itoa(services.GraniteDoclingHostPort) {
		t.Fatalf("granite-docling: %v, %v", g, err)
	}
	// The same address spelled out, and ::1, are the engine's own loopback.
	for _, base := range []string{
		"http://127.0.0.1:" + strconv.Itoa(services.GraniteDoclingHostPort),
		"http://127.0.0.1:" + strconv.Itoa(services.GraniteDoclingHostPort) + "/",
		"http://[::1]:" + strconv.Itoa(services.GraniteDoclingHostPort),
		"http://127.0.0.2:" + strconv.Itoa(services.GraniteDoclingHostPort),
	} {
		if _, err := NewGraniteDocling(GraniteDoclingConfig{Node: true, BaseURL: base}); err != nil {
			t.Errorf("BaseURL %q refused: %v", base, err)
		}
	}
}

// Every other host, port or shape is refused when the adapter is built for the
// node. Construction and refusal only: nothing here dials.
func TestNodeAdaptersRefuseAnythingButTheEnginesLoopbackPort(t *testing.T) {
	gp := strconv.Itoa(services.GraniteDoclingHostPort)
	op := strconv.Itoa(services.UnlimitedOCRHostPort)
	bad := []string{
		"http://10.0.0.5:" + gp,
		"http://example.com:" + gp,
		"https://127.0.0.1:" + gp,
		"http://localhost:" + gp, // a name, not a literal
		"http://127.0.0.1",
		"http://127.0.0.1:1",
		"http://127.0.0.1:" + op, // the other engine's port
		"http://127.0.0.1:" + gp + "/v1",
		"http://127.0.0.1:" + gp + "?x=1",
		"http://user:pw@127.0.0.1:" + gp,
		"http://0.0.0.0:" + gp,
		"http://[::]:" + gp,
		"http://127.0.0.1.evil.example:" + gp,
		"ftp://127.0.0.1:" + gp,
		"127.0.0.1:" + gp,
	}
	for _, base := range bad {
		if _, err := NewGraniteDocling(GraniteDoclingConfig{Node: true, BaseURL: base}); err == nil {
			t.Errorf("granite-docling accepted %q", base)
		}
	}
	if _, err := NewUnlimitedOCR(UnlimitedOCRConfig{Node: true, BaseURL: "http://127.0.0.1:" + gp}); err == nil {
		t.Error("unlimited-ocr accepted granite-docling's port")
	}
	// A caller-supplied client could carry a proxy or dialer: refused.
	if _, err := NewGraniteDocling(GraniteDoclingConfig{Node: true, HTTPClient: &http.Client{}}); err == nil {
		t.Error("node adapter took a caller client")
	}
	// Without Node the permissive behaviour is unchanged, for tests and embedders.
	if _, err := NewGraniteDocling(GraniteDoclingConfig{BaseURL: "http://example.com:9"}); err != nil {
		t.Errorf("non-node adapter refused a remote URL: %v", err)
	}
}

func TestNodeClientIsLoopbackOnlyAndProxyFree(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
	c := nodeClient()
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("transport %T proxy set: %v", c.Transport, ok && tr.Proxy != nil)
	}
	req, _ := http.NewRequest(http.MethodPost, "http://127.0.0.1:1/", nil)
	if c.CheckRedirect == nil || c.CheckRedirect(req, nil) != http.ErrUseLastResponse {
		t.Error("redirects are followed")
	}
	for _, addr := range []string{"10.1.2.3:80", "[2001:db8::1]:80", "93.184.216.34:80", "localhost:80", "garbage"} {
		if err := loopbackControl("tcp", addr, nil); !errors.Is(err, errNotLoopback) {
			t.Errorf("loopbackControl(%q) = %v, want refusal", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:80", "[::1]:8218", "127.1.2.3:9"} {
		if err := loopbackControl("tcp", addr, nil); err != nil {
			t.Errorf("loopbackControl(%q) = %v", addr, err)
		}
	}
}

// The dial guard is on the real dialer, not only a helper: a connection to a
// non-loopback literal fails before any packet is sent.
func TestNodeClientDialRefusesANonLoopbackAddress(t *testing.T) {
	tr := nodeClient().Transport.(*http.Transport)
	conn, err := tr.DialContext(context.Background(), "tcp", "192.0.2.1:9")
	if conn != nil {
		conn.Close()
	}
	var opErr *net.OpError
	if err == nil || !errors.As(err, &opErr) || !errors.Is(err, errNotLoopback) {
		t.Fatalf("dial err = %v, want the loopback refusal", err)
	}
}
