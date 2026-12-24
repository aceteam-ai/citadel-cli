package localmodels

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestReadGGUFHeaderUsesPinnedBoundedRange(t *testing.T) {
	prefix, size := fixtureGGUFHeader(t)
	content := append(append([]byte{}, prefix...), make([]byte, int(size)-len(prefix))...)
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/example/model-GGUF/resolve/"+testHFCommit+"/model-Q4_K_M.gguf" ||
			r.Header.Get("Range") != fmt.Sprintf("bytes=0-%d", GGUFHeaderLimit-1) {
			t.Errorf("unexpected pinned header request: %s %s", r.URL, r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", size-1, size))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content)
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL)
	client := &hfClient{base: base}
	client.http = client.newHTTPClient()
	header, err := client.readGGUFHeader(t.Context(), "example/model-GGUF", testHFCommit,
		HFFile{Path: "model-Q4_K_M.gguf", Size: int64(size), SHA256: strings.Repeat("a", 64)})
	if err != nil || requests != 1 || len(header.Tensors) != 2 {
		t.Fatalf("pinned range read = %+v, %v, requests=%d", header, err, requests)
	}
}

func TestReadGGUFHeaderRejectsForeignRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.invalid/weights", http.StatusFound)
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL)
	client := &hfClient{base: base}
	client.http = client.newHTTPClient()
	_, err := client.readGGUFHeader(context.Background(), "example/model-GGUF", testHFCommit,
		HFFile{Path: "model-Q4_K_M.gguf", Size: 100, SHA256: strings.Repeat("a", 64)})
	if err == nil {
		t.Fatal("foreign header redirect accepted")
	}
}
