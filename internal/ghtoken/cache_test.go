package ghtoken

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a manually advanced clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeMinter hands out numbered fake tokens valid for ttl.
type fakeMinter struct {
	clock *fakeClock
	ttl   time.Duration
	calls atomic.Int32
	err   error
	hook  func()
}

func (m *fakeMinter) Mint(_ context.Context, lane string) (Token, error) {
	n := m.calls.Add(1)
	if m.hook != nil {
		m.hook()
	}
	if m.err != nil {
		return Token{}, m.err
	}
	return Token{
		Value:        fmt.Sprintf("fake-token-%s-%d", lane, n),
		ExpiresAt:    m.clock.now().Add(m.ttl),
		Repositories: []string{"example/repo"},
	}, nil
}

type fakeRevoker struct {
	mu      sync.Mutex
	revoked []string
	err     error
}

func (r *fakeRevoker) Revoke(_ context.Context, tok string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.revoked = append(r.revoked, tok)
	return r.err
}

func newTestCache() (*Cache, *fakeClock, *fakeMinter, *fakeRevoker) {
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	m := &fakeMinter{clock: clk, ttl: time.Hour}
	r := &fakeRevoker{}
	return NewCache(m, r, clk.now), clk, m, r
}

func TestGetReusesUntilRefreshWindow(t *testing.T) {
	c, clk, m, _ := newTestCache()
	ctx := context.Background()
	first, err := c.Get(ctx, "lane-a")
	if err != nil {
		t.Fatal(err)
	}
	clk.advance(49 * time.Minute) // 11 minutes left
	again, err := c.Get(ctx, "lane-a")
	if err != nil {
		t.Fatal(err)
	}
	if again.Value != first.Value || m.calls.Load() != 1 {
		t.Fatalf("expected reuse, got %d mints", m.calls.Load())
	}
	clk.advance(time.Minute) // exactly 10 minutes left: stale
	next, err := c.Get(ctx, "lane-a")
	if err != nil {
		t.Fatal(err)
	}
	if next.Value == first.Value || m.calls.Load() != 2 {
		t.Fatalf("expected re-mint at the refresh window, got %d mints", m.calls.Load())
	}
}

func TestGetIsPerLane(t *testing.T) {
	c, _, m, _ := newTestCache()
	a, _ := c.Get(context.Background(), "lane-a")
	b, _ := c.Get(context.Background(), "lane-b")
	if a.Value == b.Value || m.calls.Load() != 2 {
		t.Fatalf("lanes must not share tokens")
	}
}

func TestConcurrentGetSharesOneMint(t *testing.T) {
	c, _, m, _ := newTestCache()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := c.Get(context.Background(), "lane-a"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if m.calls.Load() != 1 {
		t.Fatalf("expected one mint, got %d", m.calls.Load())
	}
}

func TestBrokerDownIsUnavailable(t *testing.T) {
	c, clk, m, _ := newTestCache()
	if _, err := c.Get(context.Background(), "lane-a"); err != nil {
		t.Fatal(err)
	}
	m.err = errors.New("connection refused")
	clk.advance(55 * time.Minute)
	_, err := c.Get(context.Background(), "lane-a")
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "github token unavailable") {
		t.Fatalf("want ErrUnavailable, got %v", err)
	}
}

func TestRejectsEmptyOrExpiredMint(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	for name, m := range map[string]Minter{
		"empty":   minterFunc(func() Token { return Token{ExpiresAt: clk.now().Add(time.Hour)} }),
		"expired": minterFunc(func() Token { return Token{Value: "fake", ExpiresAt: clk.now()} }),
	} {
		c := NewCache(m, nil, clk.now)
		if _, err := c.Get(context.Background(), "lane-a"); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: want ErrUnavailable, got %v", name, err)
		}
	}
	if _, err := NewCache(nil, nil, clk.now).Get(context.Background(), "lane-a"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("nil minter: want ErrUnavailable, got %v", err)
	}
}

type minterFunc func() Token

func (f minterFunc) Mint(context.Context, string) (Token, error) { return f(), nil }

func TestBadLane(t *testing.T) {
	c, _, _, _ := newTestCache()
	for _, lane := range []string{"", strings.Repeat("x", maxLaneLen+1)} {
		if _, err := c.Get(context.Background(), lane); !errors.Is(err, ErrBadLane) {
			t.Errorf("Get(%d bytes): %v", len(lane), err)
		}
		if err := c.Revoke(context.Background(), lane); !errors.Is(err, ErrBadLane) {
			t.Errorf("Revoke(%d bytes): %v", len(lane), err)
		}
	}
}

func TestRevokeForgetsAndRevokes(t *testing.T) {
	c, _, m, r := newTestCache()
	ctx := context.Background()
	tok, _ := c.Get(ctx, "lane-a")
	if err := c.Revoke(ctx, "lane-a"); err != nil {
		t.Fatal(err)
	}
	if len(r.revoked) != 1 || r.revoked[0] != tok.Value {
		t.Fatalf("revoked %v", r.revoked)
	}
	if len(c.Lanes()) != 0 {
		t.Fatalf("lane still listed")
	}
	// A restarted lane mints a new token.
	next, _ := c.Get(ctx, "lane-a")
	if next.Value == tok.Value || m.calls.Load() != 2 {
		t.Fatal("expected a fresh mint after revoke")
	}
	// Unknown lane is a no-op.
	if err := c.Revoke(ctx, "lane-z"); err != nil || len(r.revoked) != 1 {
		t.Fatalf("unknown lane: err=%v revoked=%d", err, len(r.revoked))
	}
}

func TestRevokeFailureStillForgets(t *testing.T) {
	c, _, m, r := newTestCache()
	ctx := context.Background()
	tok, _ := c.Get(ctx, "lane-a")
	r.err = errors.New("boom")
	err := c.Revoke(ctx, "lane-a")
	if err == nil || strings.Contains(err.Error(), tok.Value) {
		t.Fatalf("want error without the token, got %v", err)
	}
	if _, err := c.Get(ctx, "lane-a"); err != nil || m.calls.Load() != 2 {
		t.Fatal("token must be forgotten even when revoke fails")
	}
}

func TestGetRacingRevokeDoesNotServeStoppedLane(t *testing.T) {
	c, _, m, r := newTestCache()
	ctx := context.Background()
	if _, err := c.Get(ctx, "lane-a"); err != nil {
		t.Fatal(err)
	}
	e := c.entry("lane-a")
	e.mu.Lock() // a Get holding the entry while Revoke runs
	done := make(chan error, 1)
	go func() { done <- c.Revoke(ctx, "lane-a") }()
	// Wait until Revoke has removed the lane from the map.
	for len(c.Lanes()) != 0 {
		time.Sleep(time.Millisecond)
	}
	e.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(r.revoked) != 1 {
		t.Fatalf("revoked %d", len(r.revoked))
	}
	// The stale entry must refuse; a fresh Get creates a new entry.
	e.mu.Lock()
	gone := e.gone
	e.mu.Unlock()
	if !gone {
		t.Fatal("revoked entry not marked gone")
	}
	if m.calls.Load() != 1 {
		t.Fatalf("unexpected mints: %d", m.calls.Load())
	}
}

func TestTokenFormattingRedacts(t *testing.T) {
	tok := Token{Value: "fake-secret-value", ExpiresAt: time.Unix(0, 0)}
	for _, s := range []string{fmt.Sprint(tok), fmt.Sprintf("%v", tok), fmt.Sprintf("%+v", tok), fmt.Sprintf("%#v", tok), fmt.Sprintf("%v", []Token{tok})} {
		if strings.Contains(s, "fake-secret-value") {
			t.Fatalf("leaked: %s", s)
		}
	}
}

func TestGitHubRevoker(t *testing.T) {
	var gotAuth, gotMethod, gotPath string
	status := http.StatusNoContent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gotAuth, gotMethod, gotPath = req.Header.Get("Authorization"), req.Method, req.URL.Path
		w.WriteHeader(status)
		_, _ = w.Write([]byte("body-should-not-appear"))
	}))
	defer srv.Close()
	r, err := NewGitHubRevoker(srv.URL+"/api/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Revoke(context.Background(), "fake-token"); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/installation/token" || gotAuth != "Bearer fake-token" {
		t.Fatalf("got %s %s %q", gotMethod, gotPath, gotAuth)
	}
	status = http.StatusUnauthorized
	if err := r.Revoke(context.Background(), "fake-token"); err != nil {
		t.Fatalf("401 should count as revoked: %v", err)
	}
	status = http.StatusInternalServerError
	err = r.Revoke(context.Background(), "fake-token")
	if err == nil || strings.Contains(err.Error(), "fake-token") || strings.Contains(err.Error(), "body-should-not-appear") {
		t.Fatalf("got %v", err)
	}
}

func TestGitHubRevokerDoesNotFollowRedirects(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, other.URL+"/installation/token", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	r, err := NewGitHubRevoker(srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Revoke(context.Background(), "fake-token"); err == nil {
		t.Fatal("redirect must not count as success")
	}
	if hits.Load() != 0 {
		t.Fatal("redirect was followed")
	}
}

func TestNewGitHubRevokerRefusesInsecureBase(t *testing.T) {
	for _, base := range []string{"http://example.com", "ftp://example.com", "https://user:pw@example.com", "not a url", "https://example.com/?q=1"} {
		if _, err := NewGitHubRevoker(base, nil); err == nil {
			t.Errorf("accepted %q", base)
		}
	}
	for _, base := range []string{"", "https://example.com", "http://127.0.0.1:8080"} {
		if _, err := NewGitHubRevoker(base, nil); err != nil {
			t.Errorf("refused %q: %v", base, err)
		}
	}
}
