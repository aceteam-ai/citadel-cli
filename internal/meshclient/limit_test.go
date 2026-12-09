package meshclient

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const chatPath = "/v1/chat/completions"

func post(t *testing.T, url string, hold bool) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url+chatPath, strings.NewReader("{}"))
	if hold {
		req.Header.Set("X-Hold", "1")
	}
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// One listener's slots are its own: with two listeners over the same handler,
// filling one leaves the other fully available.
func TestLimitHandlerSlotsBelongToTheListener(t *testing.T) {
	hold := make(chan struct{})
	entered := make(chan struct{}, 8)
	shared := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Hold") != "" {
			entered <- struct{}{}
			<-hold
		}
		_, _ = io.WriteString(w, "ok")
	})
	a := httptest.NewServer(newLimitHandler(shared, 2, 0))
	b := httptest.NewServer(newLimitHandler(shared, 2, 0))
	t.Cleanup(b.Close)
	t.Cleanup(a.Close)
	t.Cleanup(func() { close(hold) })

	for i := 0; i < 2; i++ {
		go func() {
			req, _ := http.NewRequest(http.MethodPost, a.URL+chatPath, strings.NewReader("{}"))
			req.Header.Set("X-Hold", "1")
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("request never reached the handler")
		}
	}
	if code, body := post(t, a.URL, false); code != http.StatusTooManyRequests || !strings.Contains(body, "busy") {
		t.Fatalf("a full listener must answer 429 busy, got %d %q", code, body)
	}
	for i := 0; i < 2; i++ {
		if code, body := post(t, b.URL, false); code != http.StatusOK || body != "ok" {
			t.Fatalf("the other listener was starved: %d %q", code, body)
		}
	}
}

// A client that sends its headers and then stalls on the body holds a slot only
// until the body read deadline.
func TestLimitHandlerSlowBodyDoesNotHoldASlotPastTheDeadline(t *testing.T) {
	var reached atomic.Int32
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		_, _ = io.WriteString(w, "ok")
	})
	srv := httptest.NewServer(newLimitHandler(next, 1, 300*time.Millisecond))
	t.Cleanup(srv.Close)

	slow, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	_, _ = io.WriteString(slow, "POST "+chatPath+" HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{")
	time.Sleep(100 * time.Millisecond)

	// While the slow client holds the only slot, others are told to retry.
	if code, _ := post(t, srv.URL, false); code != http.StatusTooManyRequests {
		t.Fatalf("slot not held while the body is pending: %d", code)
	}

	_ = slow.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(slow), nil)
	if err != nil {
		t.Fatalf("the stalled request got no answer after its deadline: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("stalled body status = %d, want 408", resp.StatusCode)
	}
	if reached.Load() != 0 {
		t.Fatal("a request with an incomplete body reached the forwarding handler")
	}
	if code, body := post(t, srv.URL, false); code != http.StatusOK || body != "ok" {
		t.Fatalf("the slot was not freed at the deadline: %d %q", code, body)
	}
}

func TestLimitHandlerPassesBodyThroughVerbatimAndBoundsIt(t *testing.T) {
	var got string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		_, _ = io.WriteString(w, "ok")
	})
	h := newLimitHandler(next, 2, 0)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, chatPath, strings.NewReader(`{"a": 1}`)))
	if rec.Code != 200 || got != `{"a": 1}` {
		t.Fatalf("%d %q", rec.Code, got)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, chatPath, io.LimitReader(zeroReader{}, MaxRequestBytes+10)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d", rec.Code)
	}
	// Unknown paths and methods take no slot and are answered by the handler.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, chatPath, nil))
	if rec.Code != 200 {
		t.Fatalf("GET passed through as %d", rec.Code)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}
