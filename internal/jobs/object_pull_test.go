package jobs

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/coordinatorfetch"
	"github.com/aceteam-ai/citadel-cli/internal/nexus"
)

func objectPullFixture(t *testing.T, serve http.HandlerFunc) (*ObjectPullHandler, *nexus.Job, *httptest.Server) {
	t.Helper()
	workspace := t.TempDir()
	if !fileFetchStorageSupported(workspace) {
		t.Skip("anonymous create-only staging unavailable")
	}
	srv := httptest.NewTLSServer(serve)
	t.Cleanup(srv.Close)
	h := NewObjectPullHandler(workspace)
	h.allowIP = func(net.IP, bool) error { return nil } // fixture server only
	h.testTLSConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	job := &nexus.Job{Type: "OBJECT_PULL", Payload: map[string]string{
		"url": srv.URL + "/object?signature=synthetic-secret", "dest_path": "archive/original.bin", "max_bytes": "1024",
	}}
	return h, job, srv
}

func assertObjectPullResult(t *testing.T, raw []byte, data []byte) {
	t.Helper()
	var result struct {
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if result.Size != int64(len(data)) || result.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestObjectPullWriteOnceAndPrivateOutput(t *testing.T) {
	body := []byte("synthetic object bytes")
	current := body
	h, job, _ := objectPullFixture(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(current) })
	job.Payload["expected_size"] = fmt.Sprint(len(body))
	var logs []string
	ctx := JobContext{LogFn: func(_, msg string) { logs = append(logs, msg) }}
	first, err := h.Execute(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	assertObjectPullResult(t, first, body)
	path := filepath.Join(h.WorkspaceDir, "archive", "original.bin")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	again, err := h.Execute(ctx, job)
	if err != nil {
		t.Fatal(err)
	}
	assertObjectPullResult(t, again, body)
	after, _ := os.Stat(path)
	if !os.SameFile(before, after) {
		t.Fatal("idempotent retry rewrote destination")
	}
	current = []byte("different object bytes")
	job.Payload["expected_size"] = fmt.Sprint(len(current))
	if _, err := h.Execute(ctx, job); err == nil || !strings.Contains(err.Error(), "destination_exists") {
		t.Fatalf("changed object: %v", err)
	}
	kept, err := os.ReadFile(path)
	if err != nil || string(kept) != string(body) {
		t.Fatal("original changed")
	}
	if strings.Contains(strings.Join(logs, "\n")+string(first), "synthetic-secret") {
		t.Fatal("private URL escaped into output")
	}
}

func TestObjectPullRefusesUnsafeTransferWithoutPartialFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		serve  http.HandlerFunc
		change func(*nexus.Job)
		want   string
	}{
		{"http", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("abc")) }, func(j *nexus.Job) { j.Payload["url"] = "http://example.invalid/object?signature=synthetic-secret" }, "invalid_url"},
		{"private_ip", func(w http.ResponseWriter, _ *http.Request) { t.Error("private destination reached HTTP") }, func(j *nexus.Job) {
			j.Payload["url"] = "https://" + net.IPv4(10, 0, 0, 1).String() + "/object?signature=synthetic-secret"
		}, "transfer_failed"},
		{"redirect_to_http", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://example.invalid/object?signature=synthetic-secret")
			w.WriteHeader(http.StatusFound)
		}, nil, "invalid_url"},
		{"redirect_to_private", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://"+net.IPv4(10, 0, 0, 1).String()+"/object?signature=synthetic-secret")
			w.WriteHeader(http.StatusFound)
		}, nil, "transfer_failed"},
		{"size_cap", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("more than max")) }, func(j *nexus.Job) { j.Payload["max_bytes"] = "3" }, "size_exceeded"},
		{"expected_size", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("abc")) }, func(j *nexus.Job) { j.Payload["expected_size"] = "4" }, "size_mismatch"},
		{"files_disabled", func(w http.ResponseWriter, _ *http.Request) { t.Error("disabled job reached HTTP") }, nil, "files_disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, job, _ := objectPullFixture(t, tc.serve)
			if tc.change != nil {
				tc.change(job)
			}
			if tc.name == "files_disabled" {
				h.Disabled = true
			}
			if tc.name == "private_ip" {
				h.allowIP = nil
			}
			if tc.name == "redirect_to_private" {
				h.allowIP = func(ip net.IP, _ bool) error {
					if ip.IsLoopback() {
						return nil
					}
					return wfAssertIPAllowed(ip, false)
				}
			}
			_, err := h.Execute(JobContext{}, job)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "synthetic-secret") {
				t.Fatalf("refusal: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(h.WorkspaceDir, "archive", "original.bin")); !os.IsNotExist(err) {
				t.Fatalf("partial destination: %v", err)
			}
		})
	}
}

func TestObjectPullRefusesResolvableHTTPRedirect(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("non-HTTPS redirect was followed")
	}))
	defer plain.Close()
	h, job, _ := objectPullFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", plain.URL+"/object")
		w.WriteHeader(http.StatusFound)
	})
	_, err := h.Execute(JobContext{}, job)
	if reason, terminal := TerminalTransferRefusal(err); !terminal || reason != "invalid_url" {
		t.Fatalf("non-HTTPS redirect: %v", err)
	}
}

func TestObjectPullProductionIPPolicy(t *testing.T) {
	for _, literal := range []string{
		"100.64.0.1",             // carrier-grade NAT
		"169.254.169.254",        // link-local metadata range
		"::ffff:169.254.169.254", // mapped IPv4
		"64:ff9b::a9fe:a9fe",     // NAT64 translation of link-local IPv4
	} {
		if coordinatorfetch.PublicIP(netip.MustParseAddr(literal)) {
			t.Fatalf("protected address accepted: %s", literal)
		}
	}
}

func TestObjectPullRequiresConfiguredNodeQueue(t *testing.T) {
	h, job, _ := objectPullFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("wrong queue reached HTTP") })
	h.RequiredQueue = "jobs:v1:shell:org_synthetic:node:synthetic"
	job.SourceQueue = "jobs:v1:shell:org_synthetic"
	if _, err := h.Execute(JobContext{}, job); err == nil || !strings.Contains(err.Error(), "invalid_source_queue") {
		t.Fatalf("shared pool accepted: %v", err)
	}
	job.SourceQueue = "jobs:v1:shell:org_synthetic:node:other"
	if _, err := h.Execute(JobContext{}, job); err == nil || !strings.Contains(err.Error(), "invalid_source_queue") {
		t.Fatalf("different node accepted: %v", err)
	}
}

func TestObjectPullRevokedWhileStreamingDoesNotPublish(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-finish:
		default:
			close(finish)
		}
	})
	h, job, _ := objectPullFixture(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("first half"))
		w.(http.Flusher).Flush()
		close(started)
		select {
		case <-finish:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("second half"))
	})
	var filesEnabled atomic.Bool
	filesEnabled.Store(true)
	h.Enabled = filesEnabled.Load
	done := make(chan error, 1)
	go func() {
		_, err := h.Execute(JobContext{}, job)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("transfer did not start streaming")
	}
	filesEnabled.Store(false)
	close(finish)
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "files_disabled") {
			t.Fatalf("revoked transfer: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("revoked transfer did not finish")
	}
	if _, err := os.Lstat(filepath.Join(h.WorkspaceDir, "archive", "original.bin")); !os.IsNotExist(err) {
		t.Fatalf("revoked transfer published destination: %v", err)
	}
}

func TestObjectPullPreflightsWorkspaceFreeSpace(t *testing.T) {
	for _, tc := range []struct {
		name string
		free uint64
		err  error
		want string
	}{
		{"insufficient", 3, nil, "insufficient_space"},
		{"probe_error", 0, errors.New("synthetic probe error"), "free_space_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, job, _ := objectPullFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("preflight reached HTTP") })
			job.Payload["max_bytes"] = "4"
			h.freeBytes = func(string) (uint64, error) { return tc.free, tc.err }
			_, err := h.Execute(JobContext{}, job)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "synthetic probe error") {
				t.Fatalf("preflight refusal: %v", err)
			}
			if _, statErr := os.Lstat(filepath.Join(h.WorkspaceDir, "archive", "original.bin")); !os.IsNotExist(statErr) {
				t.Fatalf("preflight published destination: %v", statErr)
			}
		})
	}
}

func TestObjectPullTimeoutScalesWithSize(t *testing.T) {
	if objectPullTimeout(2<<30) <= objectPullTimeout(1<<20) || objectPullTimeout(2<<30) < 30*time.Minute {
		t.Fatal("large objects have too short a transfer budget")
	}
}

func TestObjectPullTimeoutAfterProgressIsTerminal(t *testing.T) {
	h, job, _ := objectPullFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")
		_, _ = w.Write([]byte("a"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	h.transferTimeout = 100 * time.Millisecond
	_, err := h.Execute(JobContext{}, job)
	if reason, terminal := TerminalTransferRefusal(err); !terminal || reason != "progress_timeout" {
		t.Fatalf("partial timeout classification: %v, %t", err, terminal)
	}
	if _, statErr := os.Lstat(filepath.Join(h.WorkspaceDir, "archive", "original.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("partial timeout published destination: %v", statErr)
	}
}

func TestObjectPullStreamsLargeGeneratedObject(t *testing.T) {
	const total = 101 << 20
	chunk := make([]byte, 64<<10)
	for i := range chunk {
		chunk[i] = byte(i)
	}
	h, job, _ := objectPullFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(total))
		for remaining := total; remaining > 0; remaining -= len(chunk) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	job.Payload["max_bytes"] = fmt.Sprint(total)
	job.Payload["expected_size"] = fmt.Sprint(total)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	raw, err := h.Execute(JobContext{}, job)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	// A whole-response buffer would allocate at least total bytes. The
	// transfer should instead allocate only a fixed copy buffer and HTTP/TLS
	// bookkeeping; keep headroom for CI runtime noise.
	if after.TotalAlloc-before.TotalAlloc > total/2 {
		t.Fatalf("transfer allocated %d bytes for a %d-byte object", after.TotalAlloc-before.TotalAlloc, total)
	}
	var result struct {
		Size int64 `json:"size"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Size != total {
		t.Fatalf("result: %s %v", raw, err)
	}
	f, err := os.Open(filepath.Join(h.WorkspaceDir, "archive", "original.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n, err := io.Copy(io.Discard, f)
	if err != nil || n != total {
		t.Fatalf("file size %d: %v", n, err)
	}
}

func TestObjectPullRefusesSymlinkParentAndLeaf(t *testing.T) {
	for _, where := range []string{"parent", "leaf"} {
		t.Run(where, func(t *testing.T) {
			h, job, _ := objectPullFixture(t, func(w http.ResponseWriter, _ *http.Request) { t.Error("symlink destination reached HTTP") })
			outside := t.TempDir()
			if where == "parent" {
				if err := os.Symlink(outside, filepath.Join(h.WorkspaceDir, "archive")); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(filepath.Join(h.WorkspaceDir, "archive"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(outside, "original.bin"), filepath.Join(h.WorkspaceDir, "archive", "original.bin")); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.Execute(JobContext{}, job); err == nil || !strings.Contains(err.Error(), "invalid_dest_path") {
				t.Fatalf("symlink refusal: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(outside, "original.bin")); !os.IsNotExist(err) {
				t.Fatalf("outside file changed: %v", err)
			}
		})
	}
}

func TestObjectPullRedirectDoesNotForwardSignedURLAsReferer(t *testing.T) {
	var referer string
	last := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referer = r.Header.Get("Referer")
		_, _ = w.Write([]byte("abc"))
	}))
	defer last.Close()
	h, job, first := objectPullFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", last.URL+"/object")
		w.WriteHeader(http.StatusFound)
	})
	pool := x509.NewCertPool()
	pool.AddCert(first.Certificate())
	pool.AddCert(last.Certificate())
	h.testTLSConfig = &tls.Config{RootCAs: pool}
	if _, err := h.Execute(JobContext{}, job); err != nil {
		t.Fatal(err)
	}
	if referer != "" {
		t.Fatal("signed query forwarded to redirect target")
	}
}
