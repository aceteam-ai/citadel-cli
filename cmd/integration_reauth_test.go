package cmd

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/status"
	"github.com/aceteam-ai/citadel-cli/internal/worker"
)

func TestFetchIntegrationReauthOnlyReachesTheMatchingDeclaration(t *testing.T) {
	png := []byte("\x89PNG-test")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "tenant-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer srv.Close()

	prev := integrationReauthDeclarations
	t.Cleanup(func() { integrationReauthDeclarations = prev })
	integrationReauthDeclarations = func() []status.IntegrationDeclaration {
		return []status.IntegrationDeclaration{
			{Integration: "whatsapp", AccountRef: "tenant-1", BaseURL: srv.URL, APIKey: "tenant-key"},
		}
	}

	art, err := fetchIntegrationReauth(context.Background(), "whatsapp", "tenant-1")
	if err != nil || !bytes.Equal(art.Data, png) || art.ContentType != "image/png" {
		t.Fatalf("got %+v, %v", art, err)
	}
	for _, c := range [][2]string{{"whatsapp", "tenant-2"}, {"wechat", "tenant-1"}, {"WhatsApp", "tenant-1"}} {
		if _, err := fetchIntegrationReauth(context.Background(), c[0], c[1]); !errors.Is(err, worker.ErrReauthUnknownIntegration) {
			t.Fatalf("%v: err = %v, want unknown integration", c, err)
		}
	}
}

func TestFetchIntegrationReauthMapsNotPending(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	prev := integrationReauthDeclarations
	t.Cleanup(func() { integrationReauthDeclarations = prev })
	integrationReauthDeclarations = func() []status.IntegrationDeclaration {
		return []status.IntegrationDeclaration{{Integration: "whatsapp", AccountRef: "default", BaseURL: srv.URL}}
	}
	if _, err := fetchIntegrationReauth(context.Background(), "whatsapp", "default"); !errors.Is(err, worker.ErrReauthNotPending) {
		t.Fatalf("err = %v, want not pending", err)
	}
}
