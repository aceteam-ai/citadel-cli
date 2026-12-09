package jobs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// teiRealisticInfo is TEI's real GET /info shape: "model_id" + "model_dtype"
// (there is no "dtype" or "shape" field).
const teiRealisticInfo = `{"model_id":"Alibaba-NLP/gte-multilingual-base","model_dtype":"float16","max_client_batch_size":32}`

// teiInfoOptions configures the stub TEI: the /info status+body, and whether
// the embedding endpoints answer (with vector dim) or 404.
type teiInfoOptions struct {
	status   int
	body     string
	dim      int
	native   bool // answer on /embed instead of /v1/embeddings
	failEmbd bool // embedding probe returns 500
}

func teiInfoServer(t *testing.T, opts teiInfoOptions) *httptest.Server {
	t.Helper()
	if opts.status == 0 {
		opts.status = http.StatusOK
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/info":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(opts.status)
			_, _ = w.Write([]byte(opts.body))
		case "/v1/embeddings", "/embed":
			if opts.failEmbd {
				http.Error(w, "probe failed", http.StatusInternalServerError)
				return
			}
			if opts.dim <= 0 || (r.URL.Path == "/embed") != opts.native {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/embed" {
				fmt.Fprint(w, "[[")
				fmt.Fprint(w, strings.TrimSuffix(strings.Repeat("0,", opts.dim), ","))
				fmt.Fprint(w, "]]")
				return
			}
			fmt.Fprintf(w, `{"data":[{"embedding":[%s]}]}`, strings.TrimSuffix(strings.Repeat("0,", opts.dim), ","))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestFetchTEIServiceInfo pins the /info-derived embedding identity a serving
// node advertises for peer embedding borrows (aceteam-ai/citadel-cli#1270):
// model from model_id, dtype from model_dtype, dim from a real one-input
// embedding probe.
func TestFetchTEIServiceInfo(t *testing.T) {
	srv := teiInfoServer(t, teiInfoOptions{body: teiRealisticInfo, dim: 768})
	info, err := FetchTEIServiceInfo(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("FetchTEIServiceInfo: %v", err)
	}
	want := TEIServiceInfo{Model: "Alibaba-NLP/gte-multilingual-base", Dtype: "float16", Dim: 768}
	if info != want {
		t.Fatalf("info = %+v, want %+v", info, want)
	}
}

// TestFetchTEIServiceInfo_RealInfoSchemaIsFloat16 pins the exact review case:
// TEI's real schema ({"model_id":...,"model_dtype":"float16",
// "max_client_batch_size":32}) yields Dtype float16 — not the old
// "dtype"/"shape" fields.
func TestFetchTEIServiceInfo_RealInfoSchemaIsFloat16(t *testing.T) {
	srv := teiInfoServer(t, teiInfoOptions{body: teiRealisticInfo, dim: 768})
	info, err := FetchTEIServiceInfo(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("FetchTEIServiceInfo: %v", err)
	}
	if info.Dtype != "float16" {
		t.Fatalf("Dtype = %q, want float16 from model_dtype", info.Dtype)
	}
}

// TestFetchTEIServiceInfo_NativeEmbedProbe pins the /embed fallback: TEI builds
// that do not answer /v1/embeddings still report their dimension via the
// native endpoint's bare [[...]] shape.
func TestFetchTEIServiceInfo_NativeEmbedProbe(t *testing.T) {
	srv := teiInfoServer(t, teiInfoOptions{body: teiRealisticInfo, dim: 384, native: true})
	info, err := FetchTEIServiceInfo(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("FetchTEIServiceInfo: %v", err)
	}
	if info.Dim != 384 {
		t.Fatalf("Dim = %d, want 384 from the native /embed probe", info.Dim)
	}
}

// TestFetchTEIServiceInfo_NoDimSource: TEI exposes no dimension source other
// than the vector a probe returns. When both probes fail, Dim stays 0 ("not
// advertised") with NO error; a dim-constrained borrower then refuses the peer.
func TestFetchTEIServiceInfo_NoDimSource(t *testing.T) {
	srv := teiInfoServer(t, teiInfoOptions{body: teiRealisticInfo, failEmbd: true})
	info, err := FetchTEIServiceInfo(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("FetchTEIServiceInfo: %v", err)
	}
	if info.Dim != 0 {
		t.Fatalf("Dim = %d, want 0 (unadvertised) when no probe answers", info.Dim)
	}
	if info.Model != "Alibaba-NLP/gte-multilingual-base" || info.Dtype != "float16" {
		t.Fatalf("info = %+v, want the /info-derived model/dtype preserved", info)
	}
}

func TestFetchTEIServiceInfo_Errors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "non-200", status: 503, body: `{}`},
		{name: "malformed json", status: 200, body: `not json`},
		{name: "missing model_id", status: 200, body: `{"model_dtype":"float16"}`},
		{name: "missing model_dtype", status: 200, body: `{"model_id":"some/model"}`},
		{name: "headless old dtype field ignored", status: 200, body: `{"dtype":"F32","shape":[768]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := teiInfoServer(t, teiInfoOptions{status: tc.status, body: tc.body, dim: 768})
			if _, err := FetchTEIServiceInfo(context.Background(), srv.URL); err == nil {
				t.Fatal("want an error, got nil")
			}
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		srv := teiInfoServer(t, teiInfoOptions{body: teiRealisticInfo, dim: 768})
		url := srv.URL
		srv.Close()
		if _, err := FetchTEIServiceInfo(context.Background(), url); err == nil {
			t.Fatal("want an error for an unreachable TEI, got nil")
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		srv := teiInfoServer(t, teiInfoOptions{body: teiRealisticInfo, dim: 768})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := FetchTEIServiceInfo(ctx, srv.URL); !errors.Is(err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %v", err)
		}
	})
}

// TestTEIBaseURL pins that the /info probe honors the same CITADEL_TEI_URL
// override the embedding operations use (one source of truth for the TEI URL).
func TestTEIBaseURL(t *testing.T) {
	t.Setenv("CITADEL_TEI_URL", "http://127.0.0.1:18102")
	if got := TEIBaseURL(); got != "http://127.0.0.1:18102" {
		t.Fatalf("TEIBaseURL() = %q", got)
	}
}
