package localmodels

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const testHFCommit = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func fakeHFClient(t *testing.T, server *httptest.Server) *hfClient {
	t.Helper()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	c := &hfClient{base: base, freeBytes: func(string) (uint64, error) { return 1 << 40, nil }}
	c.http = c.newHTTPClient()
	return c
}

func hfFixtureHandler(t *testing.T, payload []byte, digest string, download func(http.ResponseWriter, *http.Request)) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/models/example/model-GGUF/revision/main":
			fmt.Fprintf(w, `{"sha":%q}`, testHFCommit)
		case "/api/models/example/model-GGUF/tree/" + testHFCommit:
			if r.URL.Query().Get("recursive") != "true" || r.URL.Query().Get("expand") != "true" {
				t.Errorf("tree query = %s", r.URL.RawQuery)
			}
			fmt.Fprintf(w, `[{"type":"file","path":"model-Q4_K_M.gguf","size":%d,"lfs":{"oid":%q,"size":%d}}]`, len(payload), digest, len(payload))
		case "/example/model-GGUF/resolve/" + testHFCommit + "/model-Q4_K_M.gguf":
			download(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func TestHFDownloadPinnedDigestAndRepositoryStore(t *testing.T) {
	payload := []byte("a complete GGUF fixture")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	server := httptest.NewServer(hfFixtureHandler(t, payload, digest, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" || r.URL.Query().Get("download") != "true" {
			t.Errorf("unexpected download request: %s", r.URL.String())
		}
		w.Write(payload)
	}))
	defer server.Close()
	root := t.TempDir()
	result, err := fakeHFClient(t, server).download(context.Background(), root,
		HFModelRef{Repo: "example/model-GGUF", Revision: "main"}, "Q4_K_M")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "example__model-GGUF", "model-Q4_K_M.gguf")
	if result.Commit != testHFCommit || len(result.Files) != 1 || result.Files[0] != want {
		t.Fatalf("download result = %+v", result)
	}
	got, err := os.ReadFile(want)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("published bytes = %q, %v", got, err)
	}
}

func TestHFDownloadRejectsTamperBeforePublish(t *testing.T) {
	payload := []byte("corrupt GGUF")
	digest := strings.Repeat("b", 64)
	server := httptest.NewServer(hfFixtureHandler(t, payload, digest, func(w http.ResponseWriter, _ *http.Request) {
		w.Write(payload)
	}))
	defer server.Close()
	root := t.TempDir()
	_, err := fakeHFClient(t, server).download(context.Background(), root,
		HFModelRef{Repo: "example/model-GGUF", Revision: "main"}, "Q4_K_M")
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("tampered download = %v", err)
	}
	final := filepath.Join(root, "example__model-GGUF", "model-Q4_K_M.gguf")
	if _, err := os.Stat(final); !os.IsNotExist(err) {
		t.Fatalf("tampered model was published: %v", err)
	}
	if _, err := os.Stat(final + "." + digest[:16] + ".part"); !os.IsNotExist(err) {
		t.Fatalf("tampered partial was kept: %v", err)
	}
}

func TestHFDownloadResumesIncompleteRange(t *testing.T) {
	payload := []byte("a longer fixture whose interrupted transfer is resumed")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	var calls atomic.Int32
	server := httptest.NewServer(hfFixtureHandler(t, payload, digest, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.Write(payload[:10])
			return
		}
		if r.Header.Get("Range") != "bytes=10-" {
			t.Errorf("resume Range = %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 10-%d/%d", len(payload)-1, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(payload[10:])
	}))
	defer server.Close()
	c := fakeHFClient(t, server)
	root := t.TempDir()
	ref := HFModelRef{Repo: "example/model-GGUF", Revision: "main"}
	if _, err := c.download(context.Background(), root, ref, "Q4_K_M"); err == nil {
		t.Fatal("truncated transfer succeeded")
	}
	result, err := c.download(context.Background(), root, ref, "Q4_K_M")
	if err != nil || len(result.Files) != 1 || calls.Load() != 2 {
		t.Fatalf("resumed transfer = %+v, %v; calls %d", result, err, calls.Load())
	}
	got, err := os.ReadFile(result.Files[0])
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("resumed bytes = %q, %v", got, err)
	}
}

func TestHFDownloadChecksDiskBeforeTransfer(t *testing.T) {
	payload := []byte("GGUF")
	sum := sha256.Sum256(payload)
	var transfers atomic.Int32
	server := httptest.NewServer(hfFixtureHandler(t, payload, hex.EncodeToString(sum[:]), func(w http.ResponseWriter, _ *http.Request) {
		transfers.Add(1)
		w.Write(payload)
	}))
	defer server.Close()
	c := fakeHFClient(t, server)
	c.freeBytes = func(string) (uint64, error) { return uint64(len(payload)), nil }
	_, err := c.download(context.Background(), t.TempDir(),
		HFModelRef{Repo: "example/model-GGUF", Revision: "main"}, "Q4_K_M")
	if err == nil || transfers.Load() != 0 {
		t.Fatalf("disk preflight = %v; transfers %d", err, transfers.Load())
	}
}

func TestHFDownloadRejectsForeignRedirect(t *testing.T) {
	payload := []byte("GGUF")
	sum := sha256.Sum256(payload)
	server := httptest.NewServer(hfFixtureHandler(t, payload, hex.EncodeToString(sum[:]), func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.invalid/model.gguf", http.StatusFound)
	}))
	defer server.Close()
	_, err := fakeHFClient(t, server).download(context.Background(), t.TempDir(),
		HFModelRef{Repo: "example/model-GGUF", Revision: "main"}, "Q4_K_M")
	if err == nil || !strings.Contains(err.Error(), "redirect refused") {
		t.Fatalf("foreign redirect = %v", err)
	}
}

func TestHFRangeRejectsMismatchedResume(t *testing.T) {
	for _, value := range []string{"", "bytes 0-9/100", "bytes 10-99/101", "bytes 10-20/100"} {
		if err := checkHFContentRange(value, 10, 100); err == nil {
			t.Errorf("accepted range %q", value)
		}
	}
	if err := checkHFContentRange("bytes 10-99/100", 10, 100); err != nil {
		t.Fatal(err)
	}
}
