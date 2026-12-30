package whatsapp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var reauthSentinel = []byte("\x89PNG-REAUTH-SENTINEL-7f3a")

func TestReauthArtifactReturnsImageBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ReauthPath || r.Method != http.MethodGet {
			t.Errorf("got %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-API-Key") != "tenant-key" {
			t.Errorf("X-API-Key = %q", r.Header.Get("X-API-Key"))
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(reauthSentinel)
	}))
	defer srv.Close()

	got, err := NewClient(srv.URL, "").ReauthArtifact(context.Background(), "tenant-key")
	if err != nil {
		t.Fatalf("ReauthArtifact: %v", err)
	}
	if got.ContentType != "image/png" || !bytes.Equal(got.Data, reauthSentinel) {
		t.Fatalf("got %q %q", got.ContentType, got.Data)
	}
}

func TestReauthArtifact404IsNotPending(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL, "").ReauthArtifact(context.Background(), "k")
	if !errors.Is(err, ErrNoReauthPending) {
		t.Fatalf("err = %v, want ErrNoReauthPending", err)
	}
}

func TestReauthArtifactRefusalsNeverEchoBody(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"server error": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write(reauthSentinel)
		},
		"unauthorized": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write(reauthSentinel)
		},
		"non-image": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write(reauthSentinel)
		},
		"svg": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write(reauthSentinel)
		},
		"empty": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
		},
		"oversized": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(append(reauthSentinel, make([]byte, MaxReauthArtifactBytes)...))
		},
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			got, err := NewClient(srv.URL, "").ReauthArtifact(context.Background(), "k")
			if err == nil {
				t.Fatalf("want error, got artifact %d bytes", len(got.Data))
			}
			if errors.Is(err, ErrNoReauthPending) {
				t.Fatalf("err = %v, must not read as not-pending", err)
			}
			if strings.Contains(err.Error(), "REAUTH-SENTINEL") {
				t.Fatalf("error echoes artifact bytes: %v", err)
			}
		})
	}
}
