package redisapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDoRequest429IsTypedAndWindowClearsOn2xx(t *testing.T) {
	var limited atomic.Bool
	limited.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if limited.Load() {
			w.Header().Set("Retry-After", "3")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"Rate limit exceeded"}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"messageId":"1-0"}`))
	}))
	defer srv.Close()
	c := NewClient(ClientConfig{BaseURL: srv.URL, Token: "t"})

	err := c.StreamAdd(context.Background(), "s", map[string]string{"a": "b"}, 10)
	rle, ok := AsRateLimitError(err)
	if !ok {
		t.Fatalf("want typed RateLimitError, got %v", err)
	}
	if rle.RetryAfter != 3*time.Second {
		t.Fatalf("Retry-After header not parsed: %s", rle.RetryAfter)
	}
	since, retry, open := c.RateLimitWindow()
	if !open || since.IsZero() || retry != 3*time.Second {
		t.Fatalf("window not recorded: %v %v %v", since, retry, open)
	}

	limited.Store(false)
	if err := c.StreamAdd(context.Background(), "s", map[string]string{"a": "b"}, 10); err != nil {
		t.Fatal(err)
	}
	if _, _, open := c.RateLimitWindow(); open {
		t.Fatal("window must clear on the next 2xx")
	}
}

func TestConsume429KeepsTimingWithoutResponseText(t *testing.T) {
	const marker = "synthetic-consume-response-canary"
	for _, tc := range []struct {
		name, body string
		wait       time.Duration
	}{
		{"body hint", `{"error":"` + marker + `","window":"` + marker + `","retry_after":2}`, 2 * time.Second},
		{"header fallback", `{"error":"` + marker + `","window":"` + marker + `"}`, 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			var logs []string
			client := NewClient(ClientConfig{BaseURL: srv.URL, Token: "synthetic-token", DebugFunc: func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			}})
			defer client.Close()
			_, err := client.ConsumeJob(context.Background(), ConsumeRequest{Queue: "q", Group: "g", Consumer: "c", BlockMs: 1, Count: 1})
			limited, ok := AsRateLimitError(err)
			if !ok || limited.StatusCode != http.StatusTooManyRequests || limited.Wait(time.Now()) != tc.wait {
				t.Fatalf("want typed 429 with %s timing, got %v", tc.wait, err)
			}
			diagnostics := append(logs, limited.Error(), limited.Message, limited.Body, limited.Window)
			for _, text := range diagnostics {
				if strings.Contains(text, marker) {
					t.Fatal("consume response text reached retained diagnostics")
				}
			}
		})
	}
}

// A non-consume 429 body can be arbitrarily large. Its human-readable text is
// quoted into RateLimitError.Message and the debug log, so both must be bounded
// like every other error body while the numeric/time hints survive
// (citadel-cli#1690).
func TestNonConsume429BoundsMessageAndLog(t *testing.T) {
	const head = "synthetic-oversized-message-head"
	const tail = "synthetic-oversized-message-tail"
	message := head + strings.Repeat("x", 4096) + tail
	body := fmt.Sprintf(`{"error":%q,"limit":50000,"window":"day","retry_after":3}`, message)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	var logs []string
	client := NewClient(ClientConfig{BaseURL: srv.URL, Token: "synthetic-token", DebugFunc: func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}})
	defer client.Close()

	err := client.StreamAdd(context.Background(), "s", map[string]string{"a": "b"}, 10)
	limited, ok := AsRateLimitError(err)
	if !ok {
		t.Fatalf("want typed RateLimitError, got %v", err)
	}
	if limited.Message == message || !strings.Contains(limited.Message, "... (") {
		t.Fatalf("response-derived Message was not bounded: %d bytes", len(limited.Message))
	}
	if strings.Contains(limited.Message, tail) || strings.Contains(err.Error(), tail) {
		t.Fatal("oversized response tail reached the error message")
	}
	if len(limited.Message) > maxErrorBodyBytes+64 {
		t.Fatalf("bounded Message is still %d bytes", len(limited.Message))
	}
	if limited.Limit != 50000 || limited.Window != "day" || limited.RetryAfter != 3*time.Second {
		t.Fatalf("typed hints lost while bounding text: %+v", limited)
	}
	for _, line := range logs {
		if strings.Contains(line, tail) {
			t.Fatal("oversized response tail reached the debug log")
		}
		if strings.Contains(line, head) && len(line) > maxErrorBodyBytes+128 {
			t.Fatalf("debug log line is %d bytes; oversized 429 body was not bounded", len(line))
		}
	}
}

// Ping is a non-consume route whose 429 error is logged by cmd/work.go at
// startup. Its response body can be arbitrarily large, so the message it returns
// and the line it logs must be bounded like every other non-consume 429
// (citadel-cli#2369).
func TestPing429BoundsMessageAndLog(t *testing.T) {
	const head = "synthetic-ping-message-head"
	const tail = "synthetic-ping-message-tail"
	message := head + strings.Repeat("x", 4096) + tail
	body := fmt.Sprintf(`{"error":%q,"limit":50000,"window":"day","retry_after":3}`, message)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	var logs []string
	client := NewClient(ClientConfig{BaseURL: srv.URL, Token: "synthetic-token", DebugFunc: func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}})
	defer client.Close()

	err := client.Ping(context.Background())
	limited, ok := AsRateLimitError(err)
	if !ok {
		t.Fatalf("want typed RateLimitError, got %v", err)
	}
	if limited.Message == message || !strings.Contains(limited.Message, "... (") {
		t.Fatalf("response-derived Message was not bounded: %d bytes", len(limited.Message))
	}
	if strings.Contains(limited.Message, tail) || strings.Contains(err.Error(), tail) {
		t.Fatal("oversized response tail reached the ping error message")
	}
	if len(limited.Message) > maxErrorBodyBytes+64 {
		t.Fatalf("bounded Message is still %d bytes", len(limited.Message))
	}
	if limited.Body == body || strings.Contains(limited.Body, tail) || len(limited.Body) > maxErrorBodyBytes+64 {
		t.Fatalf("retained Body was not bounded: %d bytes", len(limited.Body))
	}
	if limited.Limit != 50000 || limited.Window != "day" || limited.RetryAfter != 3*time.Second {
		t.Fatalf("typed hints lost while bounding text: %+v", limited)
	}
	loggedBody := 0
	for _, line := range logs {
		if strings.Contains(line, tail) {
			t.Fatal("oversized response tail reached the debug log")
		}
		if strings.Contains(line, head) {
			loggedBody++
			if len(line) > maxErrorBodyBytes+128 {
				t.Fatalf("debug log line is %d bytes; oversized ping 429 body was not bounded", len(line))
			}
		}
	}
	if loggedBody == 0 {
		t.Fatal("ping 429 response was not logged")
	}
}

// noteRateLimited and clearRateLimited used to publish the "since" and
// "retry after" fields as two independent atomics. A reader could then observe
// an open window with a zero wait (or a stale wait) even though both writers
// saw a coherent state. The pair is advisory, but snapshots must still be
// coherent (citadel-cli#1690).
func TestRateLimitWindowSnapshotIsCoherent(t *testing.T) {
	client := &Client{}
	const retry = 7 * time.Second
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				client.noteRateLimited(retry)
				client.clearRateLimited()
			}
		}()
	}
	for i := 0; i < 100000; i++ {
		since, got, open := client.RateLimitWindow()
		if open && (since.IsZero() || got != retry) {
			close(done)
			wg.Wait()
			t.Fatalf("torn rate-limit snapshot: since=%v retry=%s open=%v", since, got, open)
		}
	}
	close(done)
	wg.Wait()
}
