package sandboxegress

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/egresspolicy"
)

// Verdicts recorded for a connection attempt.
const (
	VerdictAllowed = "allowed"
	VerdictDenied  = "denied"
)

// Reasons are a closed set, so a record never carries free text from the
// sandbox or from a resolver or dial error.
const (
	ReasonNone           = ""
	ReasonNotAllowlisted = "not_allowlisted"
	ReasonAddressDenied  = "address_denied"
	ReasonPortDenied     = "port_denied"
	ReasonMethodDenied   = "method_denied"
	ReasonBadRequest     = "bad_request"
	ReasonResolveFailed  = "resolve_failed"
	ReasonDialFailed     = "dial_failed"
	ReasonBusy           = "busy"
)

// Record is one connection attempt. Host is the name the sandbox asked for,
// reduced to host-name characters; it never carries a path, query or header.
// A denied attempt has no bytes. An allowed one is recorded when the tunnel
// closes, with the bytes copied in each direction.
type Record struct {
	Time      time.Time `json:"time"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	Verdict   string    `json:"verdict"`
	Reason    string    `json:"reason,omitempty"`
	BytesUp   int64     `json:"bytes_up"`
	BytesDown int64     `json:"bytes_down"`
}

// Resolver returns a name's addresses.
type Resolver func(ctx context.Context, host string) ([]netip.Addr, error)

// Dialer dials an address literal.
type Dialer func(ctx context.Context, network, addr string) (net.Conn, error)

// Options configures New.
type Options struct {
	// Allow is the per-task allowlist. An empty allowlist denies everything.
	Allow Allowlist
	// Policy decides which resolved addresses may be dialed. Required: a nil
	// policy is refused by New, never treated as "allow".
	Policy *egresspolicy.Policy
	// Ports lists the destination ports a tunnel may name. Nil means 443 only.
	Ports []int
	// Resolve defaults to the system resolver.
	Resolve Resolver
	// Dial defaults to a net.Dialer.
	Dial Dialer
	// Log receives every Record. Required.
	Log func(Record)
	// MaxConns bounds concurrent tunnels (default 32).
	MaxConns int
	// DialTimeout bounds resolution plus dial (default 15s).
	DialTimeout time.Duration
	// IdleTimeout closes a tunnel with no bytes in either direction (default 5m).
	IdleTimeout time.Duration
	// Now defaults to time.Now.
	Now func() time.Time
}

// Proxy is an http.Handler that serves only CONNECT tunnels to allowlisted
// names on allowed ports, resolved by the proxy and checked by egresspolicy.
type Proxy struct {
	allow   Allowlist
	policy  *egresspolicy.Policy
	ports   map[int]struct{}
	resolve Resolver
	dial    Dialer
	log     func(Record)
	slots   chan struct{}
	dialTO  time.Duration
	idle    time.Duration
	now     func() time.Time
}

// ErrMissingOption is returned by New when Policy or Log is nil.
var ErrMissingOption = errors.New("sandbox egress proxy needs a policy and a log")

// New returns a Proxy.
func New(o Options) (*Proxy, error) {
	if o.Policy == nil || o.Log == nil {
		return nil, ErrMissingOption
	}
	p := &Proxy{
		allow:   o.Allow,
		policy:  o.Policy,
		ports:   map[int]struct{}{},
		resolve: o.Resolve,
		dial:    o.Dial,
		log:     o.Log,
		dialTO:  o.DialTimeout,
		idle:    o.IdleTimeout,
		now:     o.Now,
	}
	ports := o.Ports
	if ports == nil {
		ports = []int{443}
	}
	for _, port := range ports {
		if port > 0 && port <= 65535 {
			p.ports[port] = struct{}{}
		}
	}
	if p.resolve == nil {
		p.resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	if p.dial == nil {
		var d net.Dialer
		p.dial = d.DialContext
	}
	n := o.MaxConns
	if n <= 0 {
		n = 32
	}
	p.slots = make(chan struct{}, n)
	if p.dialTO <= 0 {
		p.dialTO = 15 * time.Second
	}
	if p.idle <= 0 {
		p.idle = 5 * time.Minute
	}
	if p.now == nil {
		p.now = time.Now
	}
	return p, nil
}

func (p *Proxy) deny(w http.ResponseWriter, host string, port int, reason string) {
	p.log(Record{Time: p.now().UTC(), Host: logHost(host), Port: port, Verdict: VerdictDenied, Reason: reason})
	code := http.StatusForbidden
	switch reason {
	case ReasonBusy:
		code = http.StatusServiceUnavailable
	case ReasonResolveFailed, ReasonDialFailed:
		code = http.StatusBadGateway
	case ReasonBadRequest, ReasonMethodDenied:
		code = http.StatusBadRequest
	}
	http.Error(w, "sandbox egress: "+reason, code)
}

// ServeHTTP admits CONNECT only. Plain HTTP is refused: a sandbox reaches
// package registries and forges over TLS, and refusing it keeps one code path.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		host := ""
		if r.URL != nil {
			host = r.URL.Hostname()
		}
		p.deny(w, host, 0, ReasonMethodDenied)
		return
	}
	host, portStr, err := net.SplitHostPort(r.Host)
	port, perr := strconv.Atoi(portStr)
	if err != nil || perr != nil || port <= 0 || port > 65535 {
		p.deny(w, r.Host, 0, ReasonBadRequest)
		return
	}
	if !p.allow.Allows(host) {
		p.deny(w, host, port, ReasonNotAllowlisted)
		return
	}
	if _, ok := p.ports[port]; !ok {
		p.deny(w, host, port, ReasonPortDenied)
		return
	}
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		p.deny(w, host, port, ReasonBusy)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), p.dialTO)
	upstream, reason := p.dialChecked(ctx, host, port)
	cancel()
	if upstream == nil {
		p.deny(w, host, port, reason)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		p.deny(w, host, port, ReasonBadRequest)
		return
	}
	client, buf, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		p.log(Record{Time: p.now().UTC(), Host: logHost(host), Port: port, Verdict: VerdictDenied, Reason: ReasonBadRequest})
		return
	}
	start := p.now().UTC()
	var pending io.Reader = strings.NewReader("")
	if buf != nil && buf.Reader.Buffered() > 0 {
		// Only what the server already read past the CONNECT head; the rest
		// comes from the connection through the idle deadline.
		pending = io.LimitReader(buf.Reader, int64(buf.Reader.Buffered()))
	}
	up, down := p.tunnel(client, pending, upstream)
	p.log(Record{Time: start, Host: logHost(host), Port: port, Verdict: VerdictAllowed, BytesUp: up, BytesDown: down})
}

// dialChecked resolves host and dials one of its addresses. Every answer must
// pass the policy: a name that mixes public and internal answers is refused
// outright, so DNS rebinding has nothing to choose from.
func (p *Proxy) dialChecked(ctx context.Context, host string, port int) (net.Conn, string) {
	addrs, err := p.resolve(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, ReasonResolveFailed
	}
	for _, a := range addrs {
		if p.policy.CheckAddrPort(netip.AddrPortFrom(a, uint16(port))) != nil {
			return nil, ReasonAddressDenied
		}
	}
	for _, a := range addrs {
		c, err := p.dial(ctx, "tcp", net.JoinHostPort(a.WithZone("").Unmap().String(), strconv.Itoa(port)))
		if err == nil {
			return c, ReasonNone
		}
	}
	return nil, ReasonDialFailed
}

// tunnel answers the CONNECT and copies bytes both ways until either side
// closes or the tunnel is idle for p.idle. It returns the bytes sent upstream
// (including any the client sent after the CONNECT head) and downstream.
func (p *Proxy) tunnel(client net.Conn, pending io.Reader, upstream net.Conn) (int64, int64) {
	defer client.Close()
	defer upstream.Close()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return 0, 0
	}
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	var up, down int64
	var once sync.Once
	closeBoth := func() { _ = client.Close(); _ = upstream.Close() }
	done := make(chan struct{})
	go func() {
		n, _ := io.Copy(upstream, io.MultiReader(pending, idleReader{client, &last, p.idle}))
		up = n
		once.Do(closeBoth)
		close(done)
	}()
	down, _ = io.Copy(client, idleReader{upstream, &last, p.idle})
	once.Do(closeBoth)
	<-done
	return up, down
}

// idleReader reads with a deadline that bytes in either direction push
// forward; a tunnel silent for idle ends.
type idleReader struct {
	c    net.Conn
	last *atomic.Int64
	idle time.Duration
}

func (r idleReader) Read(b []byte) (int, error) {
	for {
		_ = r.c.SetReadDeadline(time.Unix(0, r.last.Load()).Add(r.idle))
		n, err := r.c.Read(b)
		if n > 0 {
			r.last.Store(time.Now().UnixNano())
		}
		var ne net.Error
		if n == 0 && errors.As(err, &ne) && ne.Timeout() &&
			time.Since(time.Unix(0, r.last.Load())) < r.idle {
			continue
		}
		return n, err
	}
}

// logHost keeps only characters a host name or address literal can hold, so a
// sandbox cannot write arbitrary text into its run record.
func logHost(host string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(host) {
		if b.Len() >= 253 {
			break
		}
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '-', c == ':', c == '[', c == ']', c == '_':
			b.WriteRune(c)
		}
	}
	if b.Len() == 0 {
		return "-"
	}
	return b.String()
}

// RunLog is a bounded, memory-only collector of Records for one sandbox run.
// Its Add is the Options.Log a run passes; Records is what the run record
// stores. Past max records it keeps counting allowed and denied attempts but
// drops the detail, reported as Dropped.
type RunLog struct {
	mu      sync.Mutex
	max     int
	records []Record
	dropped int
	allowed int
	denied  int
}

// NewRunLog returns a RunLog keeping at most max records (default 1000).
func NewRunLog(max int) *RunLog {
	if max <= 0 {
		max = 1000
	}
	return &RunLog{max: max}
}

// Add records r.
func (l *RunLog) Add(r Record) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r.Verdict == VerdictAllowed {
		l.allowed++
	} else {
		l.denied++
	}
	if len(l.records) >= l.max {
		l.dropped++
		return
	}
	l.records = append(l.records, r)
}

// Summary is the run record's egress section.
type Summary struct {
	Allowed int      `json:"allowed"`
	Denied  int      `json:"denied"`
	Dropped int      `json:"dropped"`
	Records []Record `json:"records"`
}

// Summary returns a copy of what has been recorded.
func (l *RunLog) Summary() Summary {
	l.mu.Lock()
	defer l.mu.Unlock()
	return Summary{Allowed: l.allowed, Denied: l.denied, Dropped: l.dropped, Records: append([]Record(nil), l.records...)}
}
