//go:build linux

package meshclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/mesh"
	"github.com/aceteam-ai/citadel-cli/internal/serviceborrow"
)

// regTable stands in for the kernel table. It cannot know the client port before
// the connection exists, so the test's dialer registers its local address right
// after Dial returns and Snapshot (called at accept) waits for it.
type regTable struct {
	uid  uint32
	mode string
	reg  chan netip.AddrPort // client local addresses registered by the dialer
	addr netip.AddrPort      // the endpoint
	n    atomic.Int32
}

func (r *regTable) Snapshot() ([]SocketEntry, error) {
	r.n.Add(1)
	if r.mode == "unreadable" {
		return nil, errors.New("table unavailable")
	}
	var client netip.AddrPort
	select {
	case client = <-r.reg:
	case <-time.After(3 * time.Second):
		return nil, errors.New("test: no client registered")
	}
	if r.mode == "none" {
		return []SocketEntry{{Local: client, Remote: netip.MustParseAddrPort("127.0.0.1:1"), State: 1, UID: r.uid}}, nil
	}
	es := []SocketEntry{
		{Local: client, Remote: r.addr, State: 1, UID: r.uid},
		// The node's own end of the same connection and an unrelated listener.
		{Local: r.addr, Remote: client, State: 1, UID: uint32(os.Getuid())},
	}
	if r.mode == "dup" {
		es = append(es, SocketEntry{Local: client, Remote: r.addr, State: 1, UID: r.uid + 1})
	}
	return es, nil
}

type loopbackSrv struct {
	addr   netip.AddrPort
	cancel context.CancelFunc
	done   chan error
	hits   *atomic.Int32
}

func startLoopback(t *testing.T, allowed []uint32, table SocketTable, h http.Handler) *loopbackSrv {
	t.Helper()
	return startLoopbackLogf(t, allowed, table, h, nil)
}

func startLoopbackLogf(t *testing.T, allowed []uint32, table SocketTable, h http.Handler, logf func(string, ...any)) *loopbackSrv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan net.Addr, 1)
	done := make(chan error, 1)
	hits := &atomic.Int32{}
	if h == nil {
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, "served")
		})
	}
	go func() {
		done <- ServeLoopback(ctx, LoopbackConfig{Addr: "127.0.0.1:0", AllowedUIDs: allowed, Table: table, Handler: h, Logf: logf, Ready: func(a net.Addr) { ready <- a }})
		close(done)
	}()
	select {
	case a := <-ready:
		t.Cleanup(func() { cancel(); <-done })
		return &loopbackSrv{addr: netip.MustParseAddrPort(a.String()), cancel: cancel, done: done, hits: hits}
	case err := <-done:
		cancel()
		t.Fatalf("did not start: %v", err)
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("did not start")
	}
	return nil
}

// dialRegistered connects and tells the fake table which client port to report.
func dialRegistered(t *testing.T, s *loopbackSrv, tb *regTable) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp4", s.addr.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	tb.reg <- netip.MustParseAddrPort(c.LocalAddr().String())
	return c
}

// startWithFake starts a server whose fake table needs the endpoint address,
// which is only known after listening: the table is told once Ready fires.
func startWithFake(t *testing.T, allowed []uint32, uid uint32, mode string, h http.Handler) (*loopbackSrv, *regTable) {
	return startWithFakeLimits(t, allowed, uid, mode, h, 0, 0)
}

// startWithFakeLimits is startWithFake with the lane's own in-flight cap and body
// read deadline (zero selects the defaults).
func startWithFakeLimits(t *testing.T, allowed []uint32, uid uint32, mode string, h http.Handler, maxInFlight int, bodyTimeout time.Duration) (*loopbackSrv, *regTable) {
	t.Helper()
	tb := &regTable{uid: uid, mode: mode, reg: make(chan netip.AddrPort, 4)}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan net.Addr, 1)
	done := make(chan error, 1)
	hits := &atomic.Int32{}
	if h == nil {
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.WriteString(w, "served")
		})
	}
	go func() {
		done <- ServeLoopback(ctx, LoopbackConfig{Addr: "127.0.0.1:0", AllowedUIDs: allowed, Table: tb, Handler: h, MaxInFlight: maxInFlight, BodyReadTimeout: bodyTimeout, Ready: func(a net.Addr) {
			tb.addr = netip.MustParseAddrPort(a.String())
			ready <- a
		}})
		close(done)
	}()
	select {
	case a := <-ready:
		t.Cleanup(func() { cancel(); <-done })
		return &loopbackSrv{addr: netip.MustParseAddrPort(a.String()), cancel: cancel, done: done, hits: hits}, tb
	case err := <-done:
		cancel()
		t.Fatalf("did not start: %v", err)
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("did not start")
	}
	return nil, nil
}

const simpleReq = "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}"

func roundTrip(t *testing.T, c net.Conn) (string, error) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(c, simpleReq); err != nil {
		return "", err
	}
	b, err := io.ReadAll(c)
	return string(b), err
}

func TestLoopbackAdmitsAListedUID(t *testing.T) {
	s, tb := startWithFake(t, []uint32{4001}, 4001, "", nil)
	out, err := roundTrip(t, dialRegistered(t, s, tb))
	if err != nil || !strings.Contains(out, "200 OK") || !strings.HasSuffix(out, "served") {
		t.Fatalf("listed uid must be served: %q %v", out, err)
	}
}

func TestLoopbackClosesAnUnlistedUIDBeforeReadingAnything(t *testing.T) {
	s, tb := startWithFake(t, []uint32{4001}, 4002, "", nil)
	c := dialRegistered(t, s, tb)
	// A complete request is on the wire; the connection must still be closed
	// with no response and the handler must never run.
	out, _ := roundTrip(t, c)
	if out != "" {
		t.Fatalf("an unlisted uid got a response: %q", out)
	}
	if s.hits.Load() != 0 {
		t.Fatal("handler ran for an unlisted uid")
	}
	if tb.n.Load() != 1 {
		t.Errorf("the table must be consulted once, at accept: %d", tb.n.Load())
	}
}

func TestLoopbackRefusesAnAmbiguousMissingOrUnreadableEntry(t *testing.T) {
	for _, mode := range []string{"dup", "none", "unreadable"} {
		s, tb := startWithFake(t, []uint32{4001, 4002}, 4001, mode, nil)
		if mode == "unreadable" {
			// No registration is consumed; the table fails at once.
			c, err := net.Dial("tcp4", s.addr.String())
			if err != nil {
				t.Fatal(err)
			}
			out, _ := roundTrip(t, c)
			if out != "" || s.hits.Load() != 0 {
				t.Errorf("%s: served %q", mode, out)
			}
			_ = c.Close()
			continue
		}
		out, _ := roundTrip(t, dialRegistered(t, s, tb))
		if out != "" || s.hits.Load() != 0 {
			t.Errorf("%s: an entry that is ambiguous or missing must refuse, got %q", mode, out)
		}
	}
}

func TestLoopbackBindsOnlyTheIPv4Loopback(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", "[::]:0", "[::1]:0", "127.0.0.2:0", "localhost:8080", ":8080", "8080", "192.0.2.1:8080"} {
		err := ServeLoopback(context.Background(), LoopbackConfig{Addr: addr, AllowedUIDs: []uint32{1}, Handler: http.NotFoundHandler()})
		if !errors.Is(err, ErrNotLoopback) {
			t.Errorf("%q: got %v, want ErrNotLoopback", addr, err)
		}
	}
	// And the real listener really is loopback only: not reachable via another
	// loopback address.
	s, _ := startWithFake(t, []uint32{4001}, 4001, "", nil)
	if !s.addr.Addr().IsLoopback() || s.addr.Addr().String() != "127.0.0.1" {
		t.Fatalf("bound %v", s.addr)
	}
	other := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.2"), s.addr.Port())
	if c, err := net.DialTimeout("tcp4", other.String(), time.Second); err == nil {
		_ = c.Close()
		t.Errorf("listener answers on %v: it must bind 127.0.0.1 only", other)
	}
}

func TestLoopbackRefusesToStartWithoutAnAllowlist(t *testing.T) {
	err := ServeLoopback(context.Background(), LoopbackConfig{Addr: "127.0.0.1:0", Handler: http.NotFoundHandler()})
	if err == nil {
		t.Fatal("an empty allowlist must not serve")
	}
}

// realTable runs against the process's own sockets in /proc/net.
func TestLoopbackRealKernelTableAdmitsOwnUIDAndRefusesOthers(t *testing.T) {
	if _, err := (ProcSocketTable{}).Snapshot(); err != nil {
		t.Skipf("/proc/net/tcp not readable here: %v", err)
	}
	own := uint32(os.Getuid())
	for _, tc := range []struct {
		name    string
		allowed []uint32
		want    bool
	}{
		{"own uid listed", []uint32{own}, true},
		{"own uid not listed", []uint32{own + 1}, false},
	} {
		s := startLoopback(t, tc.allowed, nil, nil)
		c, err := net.Dial("tcp4", s.addr.String())
		if err != nil {
			t.Fatal(err)
		}
		out, _ := roundTrip(t, c)
		_ = c.Close()
		if got := strings.HasSuffix(out, "served"); got != tc.want {
			t.Errorf("%s: served=%v want %v (%q)", tc.name, got, tc.want, out)
		}
		if !tc.want && s.hits.Load() != 0 {
			t.Errorf("%s: handler ran", tc.name)
		}
	}
}

// End to end: a pinned lane in front of the real forwarding Handler. The request
// tries every way to steer or credential the call.
func TestLoopbackLaneForwardsPinnedAndRelaysStreamWithNoCallerHeaders(t *testing.T) {
	var gotPath, gotBody string
	var gotHeader http.Header
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotHeader = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for _, c := range []string{"data: one\n\n", "data: two\n\n", "data: [DONE]\n\n"} {
			_, _ = io.WriteString(w, c)
			fl.Flush()
		}
	}))
	defer peer.Close()
	gw := &fakeGateway{conn: &serviceborrow.PeerConn{HTTP: peer.Client(), BaseURL: peer.URL}}
	var resolvedTarget string
	h := NewHandler(func(ctx context.Context, target string) (mesh.Peer, error) {
		resolvedTarget = target
		return resolveTo("100.64.0.2")(ctx, target)
	}, gw)
	s, tb := startWithFake(t, []uint32{4001}, 4001, "", NewPinnedHandler(h, "lane-peer", "lane-model"))

	body := `{"model":"lane-model","stream":true,"messages":[]}`
	req := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\nConnection: close\r\n"+
		"Authorization: Bearer secret\r\nX-Forwarded-For: 10.0.0.1\r\nCookie: a=b\r\nAccept: text/event-stream\r\n%s: another-peer\r\n\r\n%s",
		len(body), TargetHeader, body)
	c := dialRegistered(t, s, tb)
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, req)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(b) != "data: one\n\ndata: two\n\ndata: [DONE]\n\n" || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream not relayed: %d %q", resp.StatusCode, b)
	}
	if resolvedTarget != "lane-peer" {
		t.Errorf("request steered the call to %q; the lane fixes lane-peer", resolvedTarget)
	}
	if gotPath != "/v1/chat/completions" || gotBody != body {
		t.Errorf("peer saw %q %q", gotPath, gotBody)
	}
	for _, k := range []string{"Authorization", "X-Forwarded-For", "Cookie", TargetHeader} {
		if gotHeader.Get(k) != "" {
			t.Errorf("caller header %s crossed the mesh: %q", k, gotHeader.Get(k))
		}
	}
	if len(gw.connects) != 1 {
		t.Errorf("connects: %v", gw.connects)
	}
}

func TestLoopbackLaneRefusesAnotherModelWithoutContactingAPeer(t *testing.T) {
	gw := &fakeGateway{}
	var resolves atomic.Int32
	h := NewHandler(func(ctx context.Context, target string) (mesh.Peer, error) {
		resolves.Add(1)
		return resolveTo("100.64.0.2")(ctx, target)
	}, gw)
	s, tb := startWithFake(t, []uint32{4001}, 4001, "", NewPinnedHandler(h, "lane-peer", "lane-model"))
	body := `{"model":"other"}`
	c := dialRegistered(t, s, tb)
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	_, _ = io.WriteString(c, fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body))
	b, _ := io.ReadAll(c)
	if !strings.Contains(string(b), "403") || resolves.Load() != 0 || len(gw.connects) != 0 {
		t.Fatalf("response %q, resolves %d, connects %v", b, resolves.Load(), gw.connects)
	}
}

func TestLoopbackRefusesWhenAnEntryIsMissingEvenForUIDZero(t *testing.T) {
	// A failed lookup yields uid 0 alongside its error. If the error were ignored,
	// a lane that lists root would admit every connection it could not identify.
	s, tb := startWithFake(t, []uint32{0, 4001}, 4001, "none", nil)
	out, _ := roundTrip(t, dialRegistered(t, s, tb))
	if out != "" || s.hits.Load() != 0 {
		t.Fatalf("a connection with no table entry was served: %q", out)
	}
}

func TestLoopbackAdmitAddrsRefusesANonLoopbackClient(t *testing.T) {
	local := netip.MustParseAddrPort("127.0.0.1:18080")
	for _, client := range []string{"192.0.2.5:50000", "100.64.0.9:50000", "[2001:db8::1]:50000"} {
		remote := netip.MustParseAddrPort(client)
		// A table row exists and the owner is allowlisted: only the address
		// check can refuse.
		tb := &fakeTable{entries: []SocketEntry{{Local: remote, Remote: local, State: 1, UID: 4001}}}
		l := &admitTCPListener{allowed: []uint32{4001}, table: tb}
		if l.admitAddrs(local, remote) {
			t.Errorf("client %s is not on loopback and must be refused", client)
		}
	}
	remote := netip.MustParseAddrPort("127.0.0.1:50000")
	tb := &fakeTable{entries: []SocketEntry{{Local: remote, Remote: local, State: 1, UID: 4001}}}
	if !(&admitTCPListener{allowed: []uint32{4001}, table: tb}).admitAddrs(local, remote) {
		t.Error("control: a loopback client with a matching listed row must be admitted")
	}
}

func TestLoopbackNamesTheHolderWhenThePortIsTaken(t *testing.T) {
	squatter, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer squatter.Close()
	port := squatter.Addr().(*net.TCPAddr).Port
	tb := &fakeTable{entries: []SocketEntry{{Local: netip.MustParseAddrPort(squatter.Addr().String()), Remote: netip.MustParseAddrPort("0.0.0.0:0"), State: stateListen, UID: 9999}}}
	err = ServeLoopback(context.Background(), LoopbackConfig{Addr: fmt.Sprintf("127.0.0.1:%d", port), AllowedUIDs: []uint32{1}, Table: tb, Handler: http.NotFoundHandler()})
	var held *PortHeldError
	if !errors.As(err, &held) || held.Port != port || len(held.UIDs) != 1 || held.UIDs[0] != 9999 {
		t.Fatalf("got %v, want a PortHeldError naming uid 9999", err)
	}
	if !strings.Contains(err.Error(), "9999") || !strings.Contains(err.Error(), "NOT served") {
		t.Errorf("message must name the holder and say the lane is not served: %v", err)
	}
	// A table that cannot be read still refuses, just without a name.
	err = ServeLoopback(context.Background(), LoopbackConfig{Addr: fmt.Sprintf("127.0.0.1:%d", port), AllowedUIDs: []uint32{1}, Table: &fakeTable{err: errors.New("x")}, Handler: http.NotFoundHandler()})
	if !errors.As(err, &held) || len(held.UIDs) != 0 {
		t.Fatalf("got %v", err)
	}
}

func ipv6Loopback() bool {
	l, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// startLoopbackHoldingIPv6 starts a lane on a kernel-chosen port and returns once
// the lane reports it also holds [::1] on that port. The port comes from the
// IPv4 bind, so another process on the machine can transiently hold the same
// number on ::1 (as an outgoing connection's source port, say); the lane then
// logs that it could not take it and serves IPv4 only. That is a collision of
// the random port, not a fault in the lane, so try another port. Any other
// reason the IPv6 listener is missing fails the test.
func startLoopbackHoldingIPv6(t *testing.T, allowed []uint32) *loopbackSrv {
	t.Helper()
	for attempt := 0; attempt < 20; attempt++ {
		var mu sync.Mutex
		var v6Msg string
		s := startLoopbackLogf(t, allowed, nil, nil, func(format string, args ...any) {
			if m := fmt.Sprintf(format, args...); strings.Contains(m, "IPv6 loopback") {
				mu.Lock()
				v6Msg = m
				mu.Unlock()
			}
		})
		// Ready fires only after the IPv6 attempt, so the message (if any) is in.
		mu.Lock()
		msg := v6Msg
		mu.Unlock()
		if msg == "" {
			return s
		}
		if !strings.Contains(msg, "already") {
			t.Fatalf("the lane does not hold ::1 although the host has it: %s", msg)
		}
		s.cancel()
		<-s.done
	}
	t.Fatal("could not get a port free on both 127.0.0.1 and ::1 in 20 tries")
	return nil
}

// While the lane is up another user must not be able to take the IPv6 loopback
// port, and a client reaching it over ::1 is admitted by the same rule.
func TestLoopbackAlsoHoldsTheIPv6PortAndAdmitsByUIDThere(t *testing.T) {
	if !ipv6Loopback() {
		t.Skip("no IPv6 loopback on this host")
	}
	if _, err := (ProcSocketTable{}).Snapshot(); err != nil {
		t.Skipf("/proc/net/tcp not readable here: %v", err)
	}
	own := uint32(os.Getuid())
	s := startLoopbackHoldingIPv6(t, []uint32{own})
	if l, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", s.addr.Port())); err == nil {
		_ = l.Close()
		t.Fatal("another user could bind the IPv6 loopback port while the lane is up")
	}
	c, err := net.Dial("tcp6", fmt.Sprintf("[::1]:%d", s.addr.Port()))
	if err != nil {
		t.Fatalf("the lane does not answer on ::1: %v", err)
	}
	if out, _ := roundTrip(t, c); !strings.HasSuffix(out, "served") {
		t.Errorf("listed uid over ::1 not served: %q", out)
	}
	_ = c.Close()

	s2 := startLoopbackHoldingIPv6(t, []uint32{own + 1})
	c, err = net.Dial("tcp6", fmt.Sprintf("[::1]:%d", s2.addr.Port()))
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := roundTrip(t, c); out != "" || s2.hits.Load() != 0 {
		t.Errorf("an unlisted uid over ::1 was served: %q", out)
	}
	_ = c.Close()
}

// Ready must mean every loopback address the lane takes is bound: a caller told
// the lane is up dials ::1 straight away, from inside the callback.
func TestLoopbackReadyIsAfterTheIPv6Bind(t *testing.T) {
	if !ipv6Loopback() {
		t.Skip("no IPv6 loopback on this host")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dialed := make(chan error, 1)
	done := make(chan error, 1)
	go func() {
		done <- ServeLoopback(ctx, LoopbackConfig{
			Addr: "127.0.0.1:0", AllowedUIDs: []uint32{uint32(os.Getuid())}, Table: &fakeTable{},
			Handler: http.NotFoundHandler(),
			Ready: func(a net.Addr) {
				c, err := net.Dial("tcp6", fmt.Sprintf("[::1]:%d", a.(*net.TCPAddr).Port))
				if err == nil {
					_ = c.Close()
				}
				dialed <- err
			},
		})
	}()
	select {
	case err := <-dialed:
		if err != nil {
			t.Fatalf("::1 not bound when Ready fired: %v", err)
		}
	case err := <-done:
		t.Fatalf("ServeLoopback returned early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Ready never fired")
	}
	cancel()
	<-done
}

// Each lane has its own in-flight cap: a lane whose slots are all held does not
// take slots from another lane that shares the same forwarding handler.
func TestLoopbackLanesDoNotShareInFlightSlots(t *testing.T) {
	hold := make(chan struct{})
	entered := make(chan struct{}, 4)
	shared := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Hold") != "" {
			entered <- struct{}{}
			<-hold
		}
		_, _ = io.WriteString(w, "served")
	})
	laneA, tbA := startWithFakeLimits(t, []uint32{4001}, 4001, "", shared, 1, 0)
	laneB, tbB := startWithFakeLimits(t, []uint32{4001}, 4001, "", shared, 1, 0)
	t.Cleanup(func() { close(hold) })

	// Fill lane A's only slot.
	ca := dialRegistered(t, laneA, tbA)
	_ = ca.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(ca, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nX-Hold: 1\r\nContent-Length: 2\r\n\r\n{}")
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("lane A's first request never reached the handler")
	}

	// Lane A is full.
	out, err := roundTrip(t, dialRegistered(t, laneA, tbA))
	if err != nil || !strings.Contains(out, "429") || !strings.Contains(out, "busy") {
		t.Fatalf("a full lane must answer busy: %q %v", out, err)
	}
	// Lane B is unaffected.
	out, err = roundTrip(t, dialRegistered(t, laneB, tbB))
	if err != nil || !strings.Contains(out, "200 OK") || !strings.HasSuffix(out, "served") {
		t.Fatalf("a saturated lane A starved lane B: %q %v", out, err)
	}
}

// A lane that cannot take its IPv6 port logs the same REFUSED marker as one that
// cannot take IPv4, with the family and the port, so one search finds either.
func TestLoopbackIPv6PortHeldLogsRefused(t *testing.T) {
	if !ipv6Loopback() {
		t.Skip("no IPv6 loopback on this host")
	}
	var port int
	var lines []string
	var mu sync.Mutex
	for attempt := 0; attempt < 20; attempt++ {
		holder, err := net.Listen("tcp6", "[::1]:0")
		if err != nil {
			t.Fatal(err)
		}
		port = holder.Addr().(*net.TCPAddr).Port
		ctx, cancel := context.WithCancel(context.Background())
		ready := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- ServeLoopback(ctx, LoopbackConfig{
				Addr: fmt.Sprintf("127.0.0.1:%d", port), AllowedUIDs: []uint32{uint32(os.Getuid())},
				Handler: http.NotFoundHandler(),
				Logf: func(f string, a ...any) {
					mu.Lock()
					lines = append(lines, fmt.Sprintf(f, a...))
					mu.Unlock()
				},
				Ready: func(net.Addr) { close(ready) },
			})
		}()
		select {
		case <-ready:
		case err := <-done:
			// The IPv4 side of that port is taken by something else: try another.
			cancel()
			_ = holder.Close()
			var held *PortHeldError
			if errors.As(err, &held) {
				continue
			}
			t.Fatalf("ServeLoopback: %v", err)
		case <-time.After(3 * time.Second):
			t.Fatal("lane never became ready")
		}
		cancel()
		<-done
		_ = holder.Close()
		break
	}
	mu.Lock()
	defer mu.Unlock()
	var line string
	for _, l := range lines {
		if strings.Contains(l, "IPv6 loopback") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no IPv6 line logged: %q", lines)
	}
	if !strings.Contains(line, "REFUSED") || !strings.Contains(line, fmt.Sprint(port)) {
		t.Errorf("IPv6 refusal line lacks the REFUSED marker or the port: %s", line)
	}
}
