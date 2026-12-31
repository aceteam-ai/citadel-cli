package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/whatsapp"
)

const reauthPerNodeQueue = "jobs:v1:shell:org_test:node:test-node"

var reauthSentinel = []byte("\x89PNG\r\nREAUTH-SENTINEL-c41e")

func reauthJob(queue string, payload map[string]any) *Job {
	return &Job{ID: "reauth-1", Type: JobTypeIntegrationReauthArtifact, SourceQueue: queue, Payload: payload}
}

func reauthPayload() map[string]any {
	return map[string]any{"integration": "whatsapp", "account_ref": "tenant-1"}
}

type reauthLogCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *reauthLogCapture) log(format string, args ...any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, fmt.Sprintf(format, args...))
}

func (c *reauthLogCapture) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Join(c.lines, "\n")
}

// bridgeFetch wires the handler to the real whatsapp client against a test
// bridge, the same path cmd uses, so the no-leak checks cover the client too.
func bridgeFetch(baseURL string) func(context.Context, string, string) (*ReauthArtifact, error) {
	return func(ctx context.Context, integration, accountRef string) (*ReauthArtifact, error) {
		if integration != "whatsapp" || accountRef != "tenant-1" {
			return nil, ErrReauthUnknownIntegration
		}
		art, err := whatsapp.NewClient(baseURL, "").ReauthArtifact(ctx, "tenant-key")
		if errors.Is(err, whatsapp.ErrNoReauthPending) {
			return nil, ErrReauthNotPending
		}
		if err != nil {
			return nil, err
		}
		return &ReauthArtifact{ContentType: art.ContentType, Data: art.Data}, nil
	}
}

func TestIntegrationReauthRejectsNonPerNodeStreams(t *testing.T) {
	called := false
	h := NewIntegrationReauthHandler(IntegrationReauthConfig{
		Fetch: func(context.Context, string, string) (*ReauthArtifact, error) {
			called = true
			return &ReauthArtifact{ContentType: "image/png", Data: reauthSentinel}, nil
		},
	})
	for _, q := range []string{"", "jobs:v1:gpu-general", "jobs:v1:shell:org_test", "jobs:v1:tag:gpu:any"} {
		res, err := h.Execute(context.Background(), reauthJob(q, reauthPayload()), nil)
		if err != nil {
			t.Fatalf("queue %q: unexpected error %v", q, err)
		}
		if res.Status != JobStatusFailure || !strings.Contains(res.Error.Error(), "per-node stream") {
			t.Fatalf("queue %q: got %+v, want per-node refusal", q, res)
		}
	}
	if called {
		t.Fatal("Fetch ran for a non-per-node stream")
	}
}

func TestIntegrationReauthRejectsBadPayload(t *testing.T) {
	h := NewIntegrationReauthHandler(IntegrationReauthConfig{
		Fetch: func(context.Context, string, string) (*ReauthArtifact, error) {
			t.Fatal("Fetch ran for a bad payload")
			return nil, nil
		},
	})
	for _, p := range []map[string]any{
		nil,
		{"integration": "whatsapp"},
		{"account_ref": "tenant-1"},
		{"integration": "whats app", "account_ref": "tenant-1"},
		{"integration": "whatsapp", "account_ref": "../etc"},
		{"integration": "whatsapp", "account_ref": strings.Repeat("a", 65)},
	} {
		res, _ := h.Execute(context.Background(), reauthJob(reauthPerNodeQueue, p), nil)
		if res.Status != JobStatusFailure {
			t.Fatalf("payload %v: status %v, want failure", p, res.Status)
		}
	}
}

func TestIntegrationReauthReturnsArtifactWithoutLeaking(t *testing.T) {
	// Point every temp and data location at empty dirs, so any file the run
	// creates is visible afterwards.
	tmp, home := t.TempDir(), t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(reauthSentinel)
	}))
	defer srv.Close()

	logs := &reauthLogCapture{}
	h := NewIntegrationReauthHandler(IntegrationReauthConfig{Fetch: bridgeFetch(srv.URL), Log: logs.log})
	res, err := h.Execute(context.Background(), reauthJob(reauthPerNodeQueue, reauthPayload()), nil)
	if err != nil || res.Status != JobStatusSuccess {
		t.Fatalf("Execute: %+v, %v", res, err)
	}
	if res.Output["pending"] != true || res.Output["encoding"] != "base64" || res.Output["content_type"] != "image/png" {
		t.Fatalf("output = %v", res.Output)
	}
	got, err := base64.StdEncoding.DecodeString(res.Output["content"].(string))
	if err != nil || !bytes.Equal(got, reauthSentinel) {
		t.Fatalf("content does not round-trip")
	}

	encoded := base64.StdEncoding.EncodeToString(reauthSentinel)
	captured := logs.all()
	if captured == "" {
		t.Fatal("expected an operational log line")
	}
	for _, needle := range []string{"REAUTH-SENTINEL", encoded} {
		if strings.Contains(captured, needle) {
			t.Fatalf("log capture contains artifact data: %q", captured)
		}
	}
	for _, dir := range []string{tmp, home} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("run created files under %s: %v", dir, entries)
		}
	}
}

func TestIntegrationReauth404IsNotPending(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	h := NewIntegrationReauthHandler(IntegrationReauthConfig{Fetch: bridgeFetch(srv.URL)})
	res, err := h.Execute(context.Background(), reauthJob(reauthPerNodeQueue, reauthPayload()), nil)
	if err != nil || res.Status != JobStatusSuccess {
		t.Fatalf("Execute: %+v, %v", res, err)
	}
	if res.Output["pending"] != false {
		t.Fatalf("pending = %v, want false", res.Output["pending"])
	}
	for _, k := range []string{"content", "encoding", "content_type"} {
		if _, ok := res.Output[k]; ok {
			t.Fatalf("not-pending output carries %q", k)
		}
	}
}

func TestIntegrationReauthBridgeErrorNeverEchoesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write(reauthSentinel)
	}))
	defer srv.Close()
	logs := &reauthLogCapture{}
	h := NewIntegrationReauthHandler(IntegrationReauthConfig{Fetch: bridgeFetch(srv.URL), Log: logs.log})
	res, _ := h.Execute(context.Background(), reauthJob(reauthPerNodeQueue, reauthPayload()), nil)
	if res.Status != JobStatusFailure {
		t.Fatalf("status = %v, want failure", res.Status)
	}
	if strings.Contains(res.Error.Error(), "REAUTH-SENTINEL") || strings.Contains(logs.all(), "REAUTH-SENTINEL") {
		t.Fatal("bridge body leaked into the error or log")
	}
}

func TestIntegrationReauthUnknownIntegrationFails(t *testing.T) {
	h := NewIntegrationReauthHandler(IntegrationReauthConfig{Fetch: bridgeFetch("http://127.0.0.1:1")})
	res, _ := h.Execute(context.Background(), reauthJob(reauthPerNodeQueue,
		map[string]any{"integration": "wechat", "account_ref": "tenant-1"}), nil)
	if res.Status != JobStatusFailure || !errors.Is(res.Error, ErrReauthUnknownIntegration) {
		t.Fatalf("got %+v, want unknown-integration failure", res)
	}
}
