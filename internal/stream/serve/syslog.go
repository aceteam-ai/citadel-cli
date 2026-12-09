package serve

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxSyslogConns    = 64
	maxUDPDatagram    = 64 << 10
	maxOctetCountSize = 7
)

// senderPolicy admits loopback senders always and others only by prefix,
// and only on a listener the node owner bound outside loopback.
type senderPolicy struct {
	loopbackBind bool
	prefixes     []netip.Prefix
}

func newSenderPolicy(bind string, sources []string) senderPolicy {
	addr, _ := netip.ParseAddr(bind)
	p := senderPolicy{loopbackBind: addr.IsLoopback()}
	for _, s := range sources {
		if prefix, err := netip.ParsePrefix(s); err == nil {
			p.prefixes = append(p.prefixes, prefix.Masked())
		}
	}
	return p
}

func (p senderPolicy) allow(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.IsLoopback() {
		return true
	}
	if p.loopbackBind {
		return false
	}
	for _, prefix := range p.prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

type syslogSource struct {
	idx     int
	src     Source
	policy  senderPolicy
	maxLine int
	out     chan<- item
	stats   *sourceStats
	bound   atomic.Value // string
	conns   atomic.Int64
}

func (s *syslogSource) address() string {
	return net.JoinHostPort(s.src.Bind, strconv.Itoa(s.src.Port))
}

func (s *syslogSource) listening() string {
	v, _ := s.bound.Load().(string)
	return v
}

// runUDP is lossy by protocol: a full queue drops the newest datagram and
// counts it as udp_overflow. Nothing received after the last checkpoint can
// be replayed after a crash.
func (s *syslogSource) runUDP(ctx context.Context) error {
	pc, err := net.ListenPacket("udp", s.address())
	if err != nil {
		s.stats.setErr("listen failed")
		return err
	}
	s.bound.Store(pc.LocalAddr().String())
	go func() { <-ctx.Done(); pc.Close() }()
	buf := make([]byte, maxUDPDatagram)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		ua, ok := from.(*net.UDPAddr)
		if !ok || !s.policy.allow(ua.AddrPort().Addr()) {
			s.stats.drop(DropSourceRefused)
			continue
		}
		line := trimRecord(buf[:n])
		if len(line) == 0 {
			continue
		}
		it := s.record(line)
		s.stats.readOne()
		select {
		case s.out <- it:
		default:
			s.stats.drop(DropUDPOverflow)
		}
	}
}

// runTCP is lossless while connected: a full queue stops reading the socket.
// Framing is RFC 6587 octet counting when a record starts with a digit,
// otherwise newline delimited.
func (s *syslogSource) runTCP(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.address())
	if err != nil {
		s.stats.setErr("listen failed")
		return err
	}
	s.bound.Store(ln.Addr().String())
	var wg sync.WaitGroup
	var mu sync.Mutex
	open := map[net.Conn]bool{}
	go func() {
		<-ctx.Done()
		ln.Close()
		mu.Lock()
		for c := range open {
			c.Close()
		}
		mu.Unlock()
	}()
	defer wg.Wait()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		ta, ok := c.RemoteAddr().(*net.TCPAddr)
		if !ok || !s.policy.allow(ta.AddrPort().Addr()) {
			s.stats.drop(DropSourceRefused)
			c.Close()
			continue
		}
		if s.conns.Load() >= maxSyslogConns {
			s.stats.drop(DropConnRefused)
			c.Close()
			continue
		}
		mu.Lock()
		if ctx.Err() != nil {
			mu.Unlock()
			c.Close()
			return ctx.Err()
		}
		open[c] = true
		mu.Unlock()
		s.conns.Add(1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer s.conns.Add(-1)
			defer func() { mu.Lock(); delete(open, c); mu.Unlock(); c.Close() }()
			s.readConn(ctx, c)
		}()
	}
}

func (s *syslogSource) readConn(ctx context.Context, c net.Conn) {
	r := bufio.NewReaderSize(c, 64<<10)
	for {
		first, err := r.Peek(1)
		if err != nil {
			return
		}
		var line []byte
		oversize := false
		if first[0] >= '1' && first[0] <= '9' {
			line, oversize, err = s.readOctetCounted(r)
		} else {
			line, oversize, err = s.readDelimited(r)
		}
		if err != nil {
			return
		}
		line = trimRecord(line)
		if len(line) == 0 && !oversize {
			continue
		}
		it := s.record(line)
		it.oversize = oversize
		s.stats.readOne()
		if send(ctx, s.out, it) != nil {
			return
		}
	}
}

func (s *syslogSource) readOctetCounted(r *bufio.Reader) ([]byte, bool, error) {
	var n int
	for i := 0; ; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return nil, false, err
		}
		if b == ' ' {
			break
		}
		if b < '0' || b > '9' || i >= maxOctetCountSize {
			return nil, false, errors.New("invalid octet count")
		}
		n = n*10 + int(b-'0')
	}
	if n > s.maxLine {
		prefix := make([]byte, deadLetterPrefix)
		k, err := io.ReadFull(r, prefix)
		if err != nil {
			return nil, false, err
		}
		if _, err := io.CopyN(io.Discard, r, int64(n-k)); err != nil {
			return nil, false, err
		}
		return prefix, true, nil
	}
	line := make([]byte, n)
	if _, err := io.ReadFull(r, line); err != nil {
		return nil, false, err
	}
	return line, false, nil
}

func (s *syslogSource) readDelimited(r *bufio.Reader) ([]byte, bool, error) {
	var line []byte
	for {
		part, err := r.ReadSlice('\n')
		if len(line) <= s.maxLine {
			line = append(line, part...)
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil, false, err
		}
	}
	if len(line) > s.maxLine+1 {
		return line[:min(len(line), deadLetterPrefix)], true, nil
	}
	return line, false, nil
}

// record carries the transport in its reference; the evaluator appends the
// persisted per-source sequence number.
func (s *syslogSource) record(line []byte) item {
	return item{source: s.idx, line: string(line), ref: s.src.Type[len("syslog_"):], at: time.Now()}
}

func trimRecord(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r' || b[len(b)-1] == 0) {
		b = b[:len(b)-1]
	}
	return b
}
