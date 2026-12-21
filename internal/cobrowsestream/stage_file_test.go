package cobrowsestream

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/platform"
)

type stageSession struct {
	fakeSession
	calls  int
	lastID string
}

func testStageControlServer(srv *Server) *httptest.Server {
	mux := http.NewServeMux()
	srv.RegisterStageFileControlRoute(mux, func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Test-Coordinator") != "yes" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next(w, r)
		}
	})
	return httptest.NewServer(mux)
}

func (s *stageSession) CanStageFile(id string) bool { return id == "cb-owner" }

func (s *stageSession) StageFile(id, name string, data []byte) (platform.StagedFile, error) {
	s.calls++
	s.lastID = id
	if id != "cb-owner" {
		return platform.StagedFile{}, errors.New("no such session")
	}
	hash := sha256.Sum256(data)
	return platform.StagedFile{Name: name, Size: int64(len(data)), SHA256: hex.EncodeToString(hash[:])}, nil
}

func TestDirectSessionStageFile(t *testing.T) {
	allowed := true
	sess := &stageSession{}
	srv := NewServer(Config{Port: 0, FilesAllowed: func() bool { return allowed }}, sess)
	control := testStageControlServer(srv)
	defer control.Close()
	endpoint := control.URL + StageFilePath
	post := func(id, name string, data []byte, contentType string, origin bool) *http.Response {
		t.Helper()
		u := endpoint + "?id=" + url.QueryEscape(id) + "&name=" + url.QueryEscape(name)
		req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("X-Test-Coordinator", "yes")
		if origin {
			req.Header.Set("Origin", "https://untrusted.example")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	resp := post("cb-owner", "filing.pdf", []byte("private bytes"), "application/octet-stream", false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stage status = %d", resp.StatusCode)
	}
	var got platform.StagedFile
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("private bytes"))
	if got.Name != "filing.pdf" || got.Size != 13 || got.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("stage metadata = %+v", got)
	}

	for _, tc := range []struct {
		name, id, fileName, contentType string
		origin                          bool
		want                            int
	}{
		{"other session", "cb-other", "a.pdf", "application/octet-stream", false, http.StatusConflict},
		{"invalid name", "cb-owner", "../a.pdf", "application/octet-stream", false, http.StatusBadRequest},
		{"empty session", "", "a.pdf", "application/octet-stream", false, http.StatusBadRequest},
		{"wrong type", "cb-owner", "a.pdf", "text/plain", false, http.StatusUnsupportedMediaType},
		{"browser origin", "cb-owner", "a.pdf", "application/octet-stream", true, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := post(tc.id, tc.fileName, []byte("x"), tc.contentType, tc.origin)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
	allowed = false
	if resp := post("cb-owner", "a.pdf", []byte("x"), "application/octet-stream", false); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("files off status = %d", resp.StatusCode)
	}
	allowed = true
	if resp := post("cb-owner", "a.pdf", nil, "application/octet-stream", false); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty file status = %d", resp.StatusCode)
	}

	req, err := http.NewRequest(http.MethodPost, endpoint+"?id=cb-owner&name=a.pdf", bytes.NewReader(bytes.Repeat([]byte("x"), platform.MaxCobrowseStagedFileBytes+1)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Test-Coordinator", "yes")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized file status = %d", resp.StatusCode)
	}
}

func TestStageFileRequiresControlRoute(t *testing.T) {
	srv := NewServer(Config{Port: 0, FilesAllowed: func() bool { return true }}, &stageSession{})
	srv.SetSilent()
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	resp, err := http.Post("http://"+srv.BoundAddr()+StageFilePath+"?id=cb-owner&name=a.pdf", "application/octet-stream", bytes.NewReader([]byte("x")))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("plaintext stream status = %d", resp.StatusCode)
	}

	control := testStageControlServer(srv)
	defer control.Close()
	resp, err = http.Post(control.URL+StageFilePath+"?id=cb-owner&name=a.pdf", "application/octet-stream", bytes.NewReader([]byte("x")))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthenticated control status = %d", resp.StatusCode)
	}
}

type watchedBody struct {
	read bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	b.read = true
	return 0, io.EOF
}

func (b *watchedBody) Close() error { return nil }

type stageTestWriter struct{ *httptest.ResponseRecorder }

func (w *stageTestWriter) SetReadDeadline(time.Time) error { return nil }

func TestDirectSessionStageFileRejectsUnknownSessionBeforeRead(t *testing.T) {
	srv := NewServer(Config{FilesAllowed: func() bool { return true }}, &stageSession{})
	body := &watchedBody{}
	r := httptest.NewRequest(http.MethodPost, StageFilePath+"?id=unknown&name=a.pdf", nil)
	r.Body = body
	r.Header.Set("Content-Type", "application/octet-stream")
	w := &stageTestWriter{httptest.NewRecorder()}
	srv.handleStageFile(w, r)
	if w.Code != http.StatusConflict || body.read {
		t.Fatalf("status = %d, body read = %t", w.Code, body.read)
	}
}

type heldBody struct {
	once    sync.Once
	reading chan struct{}
	release chan struct{}
}

func (b *heldBody) Read(p []byte) (int, error) {
	b.once.Do(func() {
		close(b.reading)
		<-b.release
	})
	return 0, io.EOF
}

func (b *heldBody) Close() error { return nil }

func TestDirectSessionStageFileBoundsConcurrentReads(t *testing.T) {
	srv := NewServer(Config{FilesAllowed: func() bool { return true }}, &stageSession{})
	start := func(body io.ReadCloser) *http.Request {
		r := httptest.NewRequest(http.MethodPost, StageFilePath+"?id=cb-owner&name=a.pdf", nil)
		r.Body = body
		r.Header.Set("Content-Type", "application/octet-stream")
		return r
	}
	var held []*heldBody
	var done []chan int
	for range maxConcurrentStageFiles {
		body := &heldBody{reading: make(chan struct{}), release: make(chan struct{})}
		result := make(chan int, 1)
		held = append(held, body)
		done = append(done, result)
		go func() {
			w := &stageTestWriter{httptest.NewRecorder()}
			srv.handleStageFile(w, start(body))
			result <- w.Code
		}()
		<-body.reading
	}
	blocked := &watchedBody{}
	w := &stageTestWriter{httptest.NewRecorder()}
	srv.handleStageFile(w, start(blocked))
	if w.Code != http.StatusTooManyRequests || blocked.read {
		t.Fatalf("status = %d, rejected body read = %t", w.Code, blocked.read)
	}
	for i, body := range held {
		close(body.release)
		if code := <-done[i]; code != http.StatusBadRequest {
			t.Fatalf("held request status = %d", code)
		}
	}
}

type heldPayloadBody struct {
	reading chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *heldPayloadBody) Read(p []byte) (int, error) {
	b.once.Do(func() {
		close(b.reading)
		<-b.release
	})
	if len(p) > 0 {
		p[0] = 'x'
		return 1, io.EOF
	}
	return 0, io.EOF
}

func (b *heldPayloadBody) Close() error { return nil }

func TestDirectSessionStageFileRejectsRevokedPermissionBeforeWrite(t *testing.T) {
	var allowed atomic.Bool
	allowed.Store(true)
	sess := &stageSession{}
	srv := NewServer(Config{FilesAllowed: allowed.Load}, sess)
	body := &heldPayloadBody{reading: make(chan struct{}), release: make(chan struct{})}
	r := httptest.NewRequest(http.MethodPost, StageFilePath+"?id=cb-owner&name=a.pdf", nil)
	r.Body = body
	r.Header.Set("Content-Type", "application/octet-stream")
	done := make(chan int, 1)
	go func() {
		w := &stageTestWriter{httptest.NewRecorder()}
		srv.handleStageFile(w, r)
		done <- w.Code
	}()
	<-body.reading
	allowed.Store(false)
	close(body.release)
	if code := <-done; code != http.StatusForbidden || sess.calls != 0 {
		t.Fatalf("status = %d, stage calls = %d", code, sess.calls)
	}
}

func TestDirectSessionStageFileReadDeadlineReleasesSlot(t *testing.T) {
	srv := NewServer(Config{Port: 0, FilesAllowed: func() bool { return true }}, &stageSession{})
	srv.stageReadTimeout = 100 * time.Millisecond
	control := testStageControlServer(srv)
	defer control.Close()
	addr := strings.TrimPrefix(control.URL, "http://")
	for range maxConcurrentStageFiles {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := fmt.Fprintf(conn, "POST %s?id=cb-owner&name=a.pdf HTTP/1.1\r\nHost: %s\r\nX-Test-Coordinator: yes\r\nContent-Type: application/octet-stream\r\nContent-Length: 1\r\n\r\n", StageFilePath, addr); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("timed out upload status = %d", resp.StatusCode)
		}
	}
	req, err := http.NewRequest(http.MethodPost, control.URL+StageFilePath+"?id=cb-owner&name=after.pdf", bytes.NewReader([]byte("x")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Test-Coordinator", "yes")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload after stalled reads status = %d", resp.StatusCode)
	}
}
