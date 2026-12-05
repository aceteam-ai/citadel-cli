package localmodels

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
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
	if _, err := os.Stat(final + "." + digest + ".part"); !os.IsNotExist(err) {
		t.Fatalf("tampered partial was kept: %v", err)
	}
}

func TestHFDownloadMismatchKeepsPreviousModel(t *testing.T) {
	want := []byte("new GGUF")
	sum := sha256.Sum256(want)
	server := httptest.NewServer(hfFixtureHandler(t, want, hex.EncodeToString(sum[:]), func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("bad GGUF"))
	}))
	defer server.Close()
	root := t.TempDir()
	final := filepath.Join(root, "example__model-GGUF", "model-Q4_K_M.gguf")
	if err := platform.EnsurePrivateDir(filepath.Dir(final)); err != nil {
		t.Fatal(err)
	}
	old := []byte("old GGUF")
	if err := os.WriteFile(final, old, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := fakeHFClient(t, server).download(context.Background(), root,
		HFModelRef{Repo: "example/model-GGUF", Revision: "main"}, "Q4_K_M"); err == nil {
		t.Fatal("tampered replacement succeeded")
	}
	got, err := os.ReadFile(final)
	if err != nil || !bytes.Equal(got, old) {
		t.Fatalf("previous model was changed: %q, %v", got, err)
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

type finalEOFReader struct {
	data []byte
}

func (r *finalEOFReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}

func TestHFCopyModelHandlesFinalBytesWithEOF(t *testing.T) {
	payload := []byte("complete model")
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{name: "complete", data: payload},
		{name: "truncated", data: payload[:len(payload)-1], want: io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			output, err := os.CreateTemp(root, "model-partial-")
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()
			err = (&hfClient{}).copyModel(context.Background(), root, output,
				&finalEOFReader{data: append([]byte(nil), tc.data...)}, int64(len(payload)))
			if !errors.Is(err, tc.want) {
				t.Fatalf("copyModel error = %v, want %v", err, tc.want)
			}
			if tc.want == nil {
				got, err := os.ReadFile(output.Name())
				if err != nil || !bytes.Equal(got, payload) {
					t.Fatalf("copied bytes = %q, %v", got, err)
				}
			}
		})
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

func TestHFGitBlobDigest(t *testing.T) {
	payload := []byte("small GGUF fixture")
	filename := filepath.Join(t.TempDir(), "small.gguf")
	if err := os.WriteFile(filename, payload, 0600); err != nil {
		t.Fatal(err)
	}
	gitBlob := append([]byte(fmt.Sprintf("blob %d\x00", len(payload))), payload...)
	digest := sha1.Sum(gitBlob)
	file := HFFile{Path: "small.gguf", Size: int64(len(payload)), GitSHA1: hex.EncodeToString(digest[:])}
	if err := validateHFFile(file); err != nil {
		t.Fatal(err)
	}
	if err := verifyHFFile(filename, file); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyHFFile(filename, file); err == nil {
		t.Fatal("accepted a changed git blob")
	}
}

func TestHFRepoFoldersDoNotCollideOnUnderscores(t *testing.T) {
	a := hfRepoDirName("foo__bar/baz")
	b := hfRepoDirName("foo/bar__baz")
	if a == b || a != "foo%5F%5Fbar__baz" || b != "foo__bar%5F%5Fbaz" {
		t.Fatalf("repo folders collide: %q, %q", a, b)
	}
}

func TestHFPreflightCreditsVerifiedAndPartialBytes(t *testing.T) {
	root := t.TempDir()
	payload := []byte("a complete model fixture")
	sum := sha256.Sum256(payload)
	file := HFFile{Path: "model-Q4_K_M.gguf", Size: int64(len(payload)), SHA256: hex.EncodeToString(sum[:])}
	final := filepath.Join(root, file.Path)
	partial := hfPartialPath(final, file)
	if err := os.WriteFile(partial, payload[:5], 0600); err != nil {
		t.Fatal(err)
	}
	remaining, err := hfOutstandingBytes(root, []HFFile{file})
	if err != nil || remaining != uint64(len(payload)-5) {
		t.Fatalf("partial credit = %d, %v", remaining, err)
	}
	if err := os.WriteFile(final, payload, 0600); err != nil {
		t.Fatal(err)
	}
	remaining, err = hfOutstandingBytes(root, []HFFile{file})
	if err != nil || remaining != 0 {
		t.Fatalf("verified file credit = %d, %v", remaining, err)
	}
}

type cancelAfterFirstRead struct {
	cancel context.CancelFunc
	read   bool
}

func (r *cancelAfterFirstRead) Read(out []byte) (int, error) {
	if r.read {
		return 0, fmt.Errorf("read continued after cancellation")
	}
	r.read = true
	r.cancel()
	return copy(out, "partial"), nil
}

func TestHFTransferCancelKeepsPartialBytes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := t.TempDir()
	part := filepath.Join(root, "model.part")
	output, err := os.Create(part)
	if err != nil {
		t.Fatal(err)
	}
	client := &hfClient{freeBytes: func(string) (uint64, error) { return 1 << 40, nil }}
	err = client.copyModel(ctx, root, output, &cancelAfterFirstRead{cancel: cancel}, 20)
	if err := output.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled transfer = %v", err)
	}
	data, err := os.ReadFile(part)
	if err != nil || string(data) != "partial" {
		t.Fatalf("partial after cancel = %q, %v", data, err)
	}
}

func TestHFNextPageKeepsPinnedTree(t *testing.T) {
	base, _ := url.Parse("https://huggingface.co")
	path := "/api/models/example/model-GGUF/tree/" + testHFCommit
	good := "<https://huggingface.co" + path + "?recursive=true&expand=true&cursor=next>; rel=\"next\""
	if next, err := hfNextPage(good, base, path); err != nil || !strings.Contains(next, "cursor=next") {
		t.Fatalf("pinned pagination = %q, %v", next, err)
	}
	for _, link := range []string{
		"<https://huggingface.co/api/models/example/model-GGUF/tree/main?recursive=true&expand=true&cursor=next>; rel=\"next\"",
		"<https://example.invalid" + path + "?recursive=true&expand=true&cursor=next>; rel=\"next\"",
	} {
		if _, err := hfNextPage(link, base, path); err == nil {
			t.Errorf("accepted foreign page %q", link)
		}
	}
}
