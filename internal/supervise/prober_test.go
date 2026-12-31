package supervise

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func portOf(t *testing.T, addr string) int {
	t.Helper()
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return n
}

func TestProbeHTTP(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		if r.URL.Path == "/slow" {
			time.Sleep(500 * time.Millisecond)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	port := portOf(t, srv.Listener.Addr().String())
	p := NewProber(nil)
	ctx := context.Background()

	if r := p.Probe(ctx, HealthCheck{Kind: ProbeHTTP, Port: port, Path: "/health"}); !r.Healthy {
		t.Fatalf("2xx should be healthy: %+v", r)
	}
	status = http.StatusNoContent
	if r := p.Probe(ctx, HealthCheck{Kind: ProbeHTTP, Port: port}); !r.Healthy {
		t.Fatalf("204 should be healthy: %+v", r)
	}
	status = http.StatusServiceUnavailable
	if r := p.Probe(ctx, HealthCheck{Kind: ProbeHTTP, Port: port}); r.Healthy || r.Reason != "status_503" {
		t.Fatalf("503 should fail: %+v", r)
	}
	status = http.StatusOK
	if r := p.Probe(ctx, HealthCheck{Kind: ProbeHTTP, Port: port, Path: "/redirect"}); r.Healthy {
		t.Fatalf("a redirect must not be followed: %+v", r)
	}
	r := p.Probe(ctx, HealthCheck{Kind: ProbeHTTP, Port: port, Path: "/slow", Timeout: 50 * time.Millisecond})
	if r.Healthy || r.Reason != "timeout" {
		t.Fatalf("timeout not enforced: %+v", r)
	}
}

func TestProbeHTTPDialsLoopbackOnly(t *testing.T) {
	// A path cannot smuggle another host: the transport dials the fixed
	// loopback address whatever the URL says.
	for _, path := range []string{"//evil.example/", "http://evil.example/", "/a b", "/x#y"} {
		if err := (HealthCheck{Kind: ProbeHTTP, Port: 80, Path: path}).Validate(); err == nil {
			t.Fatalf("path %q accepted", path)
		}
	}
}

func TestProbeTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := portOf(t, ln.Addr().String())
	p := NewProber(nil)
	if r := p.Probe(context.Background(), HealthCheck{Kind: ProbeTCP, Port: port}); !r.Healthy {
		t.Fatalf("listening port should be healthy: %+v", r)
	}
	_ = ln.Close()
	if r := p.Probe(context.Background(), HealthCheck{Kind: ProbeTCP, Port: port}); r.Healthy {
		t.Fatal("closed port must fail")
	}
}

func TestProbeCommand(t *testing.T) {
	var got []string
	code := 0
	var runErr error
	p := NewProber(func(_ context.Context, argv []string) (int, error) {
		got = argv
		return code, runErr
	})
	hc := HealthCheck{Kind: ProbeCommand, Command: []string{"pg_isready", "-h", "127.0.0.1; rm -rf /"}}
	if r := p.Probe(context.Background(), hc); !r.Healthy {
		t.Fatalf("exit 0 should be healthy: %+v", r)
	}
	if len(got) != 3 || got[2] != "127.0.0.1; rm -rf /" {
		t.Fatalf("argv must pass through untouched, got %q", got)
	}
	code = 1
	if r := p.Probe(context.Background(), hc); r.Healthy || r.Reason != "exit_1" {
		t.Fatalf("non-zero exit must fail: %+v", r)
	}
	code, runErr = 0, errors.New("engine unreachable")
	if r := p.Probe(context.Background(), hc); r.Healthy {
		t.Fatal("a runner error must fail closed")
	}
	if r := NewProber(nil).Probe(context.Background(), hc); r.Healthy || r.Reason != "no_command_runner" {
		t.Fatalf("missing runner must fail closed: %+v", r)
	}
}

func TestProbeCommandTimeout(t *testing.T) {
	p := NewProber(func(ctx context.Context, _ []string) (int, error) {
		<-ctx.Done()
		return -1, ctx.Err()
	})
	r := p.Probe(context.Background(), HealthCheck{Kind: ProbeCommand, Command: []string{"x"}, Timeout: 20 * time.Millisecond})
	if r.Healthy || r.Reason != "timeout" {
		t.Fatalf("got %+v", r)
	}
}

func TestHealthCheckValidate(t *testing.T) {
	bad := []HealthCheck{
		{Kind: "exec"},
		{Kind: ProbeHTTP},
		{Kind: ProbeHTTP, Port: 70000},
		{Kind: ProbeTCP, Port: 80, Path: "/x"},
		{Kind: ProbeTCP, Port: 80, Command: []string{"x"}},
		{Kind: ProbeCommand},
		{Kind: ProbeCommand, Command: []string{""}},
		{Kind: ProbeCommand, Command: []string{"x"}, Port: 80},
		{Kind: ProbeCommand, Command: []string{"a\x00b"}},
		{Kind: ProbeTCP, Port: 80, Timeout: -1},
	}
	for i, hc := range bad {
		if hc.Validate() == nil {
			t.Errorf("case %d accepted: %+v", i, hc)
		}
		if r := NewProber(nil).Probe(context.Background(), hc); r.Healthy {
			t.Errorf("case %d probed healthy", i)
		}
	}
	if (HealthCheck{Timeout: time.Hour}).timeout() != MaxProbeTimeout {
		t.Error("timeout not capped")
	}
}
