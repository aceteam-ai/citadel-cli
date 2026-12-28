package sandboxegress

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/egresspolicy"
)

func TestParseAllowlist(t *testing.T) {
	a, err := ParseAllowlist([]string{"GitHub.com.", "*.npmjs.org", "github.com"})
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]bool{
		"github.com":           true,
		"GITHUB.COM.":          true,
		"api.github.com":       false,
		"registry.npmjs.org":   true,
		"npmjs.org":            false,
		"evilnpmjs.org":        false,
		"example.com":          false,
		"192.0.2.1":            false,
		"":                     false,
		"github.com:443":       false,
		"a.registry.npmjs.org": true,
	} {
		if got := a.Allows(host); got != want {
			t.Errorf("Allows(%q) = %v, want %v", host, got, want)
		}
	}
	for _, bad := range [][]string{
		{"192.0.2.1"}, {"::1"}, {"*.com"}, {"*"}, {"https://github.com"}, {"github.com/x"},
		{"github.com:443"}, {""}, {"-bad.com"}, {"a..b"}, {"1.2.3"}, {"exa mple.com"},
		make([]string, MaxAllowlistEntries+1),
	} {
		if _, err := ParseAllowlist(bad); !errors.Is(err, ErrInvalidAllowlist) {
			t.Errorf("ParseAllowlist(%q) err = %v, want ErrInvalidAllowlist", bad, err)
		}
	}
	empty, err := ParseAllowlist(nil)
	if err != nil || !empty.Empty() || empty.Allows("github.com") {
		t.Fatalf("empty allowlist: %v %v", empty, err)
	}
}

// fixture runs a Proxy whose resolver maps names to documentation-free public
// addresses (or internal ones), and whose dialer sends the one public address
// to a local echo server: the proxy must check the public address and the
// test still never leaves the machine.
type fixture struct {
	proxyAddr string
	log       *RunLog
	dialed    []string
	mu        sync.Mutex
}

const publicAddr = "203.0.114.10" // not on any reserved list; never dialed for real

func newFixture(t *testing.T, allow []string, dns map[string][]string) *fixture {
	t.Helper()
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { echo.Close() })
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	al, err := ParseAllowlist(allow)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{log: NewRunLog(0)}
	pol := egresspolicy.New(egresspolicy.Options{Interfaces: func() ([]netip.Prefix, error) {
		return []netip.Prefix{netip.MustParsePrefix("127.0.0.1/8")}, nil
	}})
	p, err := New(Options{
		Allow:  al,
		Policy: pol,
		Log:    f.log.Add,
		Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			var out []netip.Addr
			for _, s := range dns[host] {
				out = append(out, netip.MustParseAddr(s))
			}
			if len(out) == 0 {
				return nil, errors.New("no such host")
			}
			return out, nil
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			f.mu.Lock()
			f.dialed = append(f.dialed, addr)
			f.mu.Unlock()
			if addr != net.JoinHostPort(publicAddr, "443") {
				return nil, errors.New("test dialer: unexpected address")
			}
			var d net.Dialer
			return d.DialContext(ctx, network, echo.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	f.proxyAddr = srv.Listener.Addr().String()
	return f
}

func (f *fixture) connect(t *testing.T, target string) (net.Conn, *bufio.Reader, int) {
	t.Helper()
	c, err := net.Dial("tcp", f.proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "CONNECT "+target+" HTTP/1.1\r\nHost: "+target+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	return c, br, resp.StatusCode
}

func waitRecords(t *testing.T, l *RunLog, n int) Summary {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s := l.Summary()
		if len(s.Records) >= n || time.Now().After(deadline) {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestProxyAllowsListedHostAndLogsBytes(t *testing.T) {
	f := newFixture(t, []string{"forge.example"}, map[string][]string{"forge.example": {publicAddr}})
	c, br, code := f.connect(t, "forge.example:443")
	if code != http.StatusOK {
		t.Fatalf("CONNECT status %d", code)
	}
	if _, err := io.WriteString(c, "hello"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "hello" {
		t.Fatalf("echo = %q, %v", got, err)
	}
	c.Close()
	s := waitRecords(t, f.log, 1)
	if s.Allowed != 1 || s.Denied != 0 || len(s.Records) != 1 {
		t.Fatalf("summary = %+v", s)
	}
	r := s.Records[0]
	if r.Verdict != VerdictAllowed || r.Host != "forge.example" || r.Port != 443 || r.BytesUp != 5 || r.BytesDown != 5 {
		t.Fatalf("record = %+v", r)
	}
}

func TestProxyDeniesAndLogs(t *testing.T) {
	dns := map[string][]string{
		"forge.example": {publicAddr},
		"lan.example":   {"192.168.1.20"},
		"mesh.example":  {"100.64.3.4"},
		"meta.example":  {"169.254.169.254"},
		"mixed.example": {publicAddr, "10.0.0.5"},
		"other.example": {publicAddr},
		"self.example":  {"127.0.0.1"},
	}
	f := newFixture(t, []string{"forge.example", "lan.example", "mesh.example", "meta.example", "mixed.example", "self.example", "gone.example"}, dns)
	cases := []struct {
		target, reason string
	}{
		{"other.example:443", ReasonNotAllowlisted},
		{"lan.example:443", ReasonAddressDenied},
		{"mesh.example:443", ReasonAddressDenied},
		{"meta.example:443", ReasonAddressDenied},
		{"mixed.example:443", ReasonAddressDenied},
		{"self.example:443", ReasonAddressDenied},
		{"192.168.1.20:443", ReasonNotAllowlisted},
		{"100.64.3.4:443", ReasonNotAllowlisted},
		{"forge.example:22", ReasonPortDenied},
		{"gone.example:443", ReasonResolveFailed},
	}
	for _, tc := range cases {
		c, _, code := f.connect(t, tc.target)
		c.Close()
		if code == http.StatusOK {
			t.Errorf("%s: tunnel opened", tc.target)
		}
	}
	s := waitRecords(t, f.log, len(cases))
	if s.Denied != len(cases) || s.Allowed != 0 {
		t.Fatalf("summary = %+v", s)
	}
	for i, tc := range cases {
		r := s.Records[i]
		if r.Verdict != VerdictDenied || r.Reason != tc.reason || r.BytesUp != 0 || r.BytesDown != 0 {
			t.Errorf("%s: record = %+v, want reason %s", tc.target, r, tc.reason)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.dialed) != 0 {
		t.Fatalf("denied attempts dialed %v", f.dialed)
	}
}

func TestProxyRefusesPlainHTTPAndSanitizesHost(t *testing.T) {
	f := newFixture(t, []string{"forge.example"}, nil)
	c, err := net.Dial("tcp", f.proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, "GET http://forge.example/x?token=secret HTTP/1.1\r\nHost: forge.example\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		t.Fatal("plain HTTP forwarded")
	}
	s := waitRecords(t, f.log, 1)
	r := s.Records[0]
	if r.Reason != ReasonMethodDenied || r.Host != "forge.example" || strings.Contains(r.Host, "secret") {
		t.Fatalf("record = %+v", r)
	}
	if got := logHost("evil\n\"host\" x"); got != "evilhostx" {
		t.Fatalf("logHost = %q", got)
	}
}

func TestNewRequiresPolicyAndLog(t *testing.T) {
	if _, err := New(Options{Log: func(Record) {}}); !errors.Is(err, ErrMissingOption) {
		t.Fatalf("nil policy: %v", err)
	}
	if _, err := New(Options{Policy: egresspolicy.New(egresspolicy.Options{})}); !errors.Is(err, ErrMissingOption) {
		t.Fatalf("nil log: %v", err)
	}
}

func TestRunLogBounds(t *testing.T) {
	l := NewRunLog(2)
	for i := 0; i < 3; i++ {
		l.Add(Record{Verdict: VerdictDenied})
	}
	l.Add(Record{Verdict: VerdictAllowed})
	s := l.Summary()
	if len(s.Records) != 2 || s.Dropped != 2 || s.Denied != 3 || s.Allowed != 1 {
		t.Fatalf("summary = %+v", s)
	}
}
