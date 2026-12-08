package jobs

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func teiInfoServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/info" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestFetchTEIServiceInfo pins the /info-derived embedding identity a serving
// node advertises for peer embedding borrows (aceteam-ai/citadel-cli#1270):
// dtype verbatim, dim from the advertised shape's last axis.
func TestFetchTEIServiceInfo(t *testing.T) {
	srv := teiInfoServer(t, 200, `{"dtype":"F32","shape":[512,768],"max_batch_size":128}`)
	info, err := FetchTEIServiceInfo(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("FetchTEIServiceInfo: %v", err)
	}
	if info.Dtype != "F32" || info.Dim != 768 {
		t.Fatalf("info = %+v, want Dtype=F32 Dim=768", info)
	}
}

// TestFetchTEIServiceInfo_NoShape: a TEI build whose /info omits the shape
// advertises dim 0 ("not advertised"); the caller's identity check then refuses
// a dim-constrained borrower rather than guessing.
func TestFetchTEIServiceInfo_NoShape(t *testing.T) {
	srv := teiInfoServer(t, 200, `{"dtype":"F16"}`)
	info, err := FetchTEIServiceInfo(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("FetchTEIServiceInfo: %v", err)
	}
	if info.Dtype != "F16" || info.Dim != 0 {
		t.Fatalf("info = %+v, want Dtype=F16 Dim=0", info)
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
		{name: "empty dtype", status: 200, body: `{"shape":[768]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := teiInfoServer(t, tc.status, tc.body)
			if _, err := FetchTEIServiceInfo(context.Background(), srv.URL); err == nil {
				t.Fatal("want an error, got nil")
			}
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		srv := teiInfoServer(t, 200, `{"dtype":"F32"}`)
		url := srv.URL
		srv.Close()
		if _, err := FetchTEIServiceInfo(context.Background(), url); err == nil {
			t.Fatal("want an error for an unreachable TEI, got nil")
		}
	})
	t.Run("cancelled context", func(t *testing.T) {
		srv := teiInfoServer(t, 200, `{"dtype":"F32"}`)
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
