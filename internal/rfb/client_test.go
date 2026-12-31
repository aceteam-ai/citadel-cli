package rfb

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/vncdes"
)

const testPassword = "SENTINEL-vnc-pw-7f3a"

// serverConfig scripts the fake RFB server's handshake.
type serverConfig struct {
	version  string // default "RFB 003.008\n"
	types    []byte // default {2}
	password string // the password the server checks; default testPassword
	failAuth bool
	width    int
	height   int
	name     []byte
	// nameLen overrides the advertised name length (the bytes are not
	// sent), to test refusal before allocation.
	nameLen int
}

// clientMsg is one message the fake server parsed from the client.
type clientMsg struct {
	typ  byte
	body []byte
}

type fakeServer struct {
	conn net.Conn
	// handshake results
	shared      byte
	pixelFormat []byte
	encodings   []int32
	msgs        chan clientMsg
}

// startPair runs the fake server handshake on one end of a pipe and the
// client Handshake on the other. hsErr reports the server side's error.
func startPair(t *testing.T, cfg serverConfig, opts Options) (*Client, *fakeServer, error) {
	t.Helper()
	if cfg.version == "" {
		cfg.version = "RFB 003.008\n"
	}
	if cfg.types == nil {
		cfg.types = []byte{securityVNCAuth}
	}
	if cfg.password == "" {
		cfg.password = testPassword
	}
	if cfg.width == 0 {
		cfg.width, cfg.height = 4, 3
	}
	if cfg.name == nil && cfg.nameLen == 0 {
		cfg.name = []byte("test-vm")
	}
	cconn, sconn := net.Pipe()
	srv := &fakeServer{conn: sconn, msgs: make(chan clientMsg, 1024)}
	hsDone := make(chan error, 1)
	go func() { hsDone <- srv.handshake(cfg) }()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c, err := Handshake(ctx, cconn, testPassword, opts)
	if err != nil {
		_ = sconn.Close()
		<-hsDone
		return nil, srv, err
	}
	if serr := <-hsDone; serr != nil {
		t.Fatalf("fake server handshake: %v", serr)
	}
	go srv.readClient()
	t.Cleanup(func() {
		_ = c.Close()
		_ = sconn.Close()
	})
	return c, srv, nil
}

func (s *fakeServer) handshake(cfg serverConfig) error {
	if _, err := s.conn.Write([]byte(cfg.version)); err != nil {
		return err
	}
	ver := make([]byte, 12)
	if _, err := io.ReadFull(s.conn, ver); err != nil {
		return err
	}
	if string(ver) != "RFB 003.008\n" {
		return errors.New("client sent wrong version")
	}
	if _, err := s.conn.Write(append([]byte{byte(len(cfg.types))}, cfg.types...)); err != nil {
		return err
	}
	var choice [1]byte
	if _, err := io.ReadFull(s.conn, choice[:]); err != nil {
		return err
	}
	if choice[0] != securityVNCAuth {
		return errors.New("client chose a type other than VNC auth")
	}
	challenge := []byte("0123456789abcdef")
	if _, err := s.conn.Write(challenge); err != nil {
		return err
	}
	resp := make([]byte, 16)
	if _, err := io.ReadFull(s.conn, resp); err != nil {
		return err
	}
	block, _ := vncdes.NewCipher([]byte(cfg.password))
	want := make([]byte, 16)
	block.Encrypt(want[0:8], challenge[0:8])
	block.Encrypt(want[8:16], challenge[8:16])
	if cfg.failAuth || !bytes.Equal(resp, want) {
		reason := "bad password"
		b := make([]byte, 8+len(reason))
		binary.BigEndian.PutUint32(b[0:4], 1)
		binary.BigEndian.PutUint32(b[4:8], uint32(len(reason)))
		copy(b[8:], reason)
		_, err := s.conn.Write(b)
		return err
	}
	if _, err := s.conn.Write([]byte{0, 0, 0, 0}); err != nil {
		return err
	}
	var shared [1]byte
	if _, err := io.ReadFull(s.conn, shared[:]); err != nil {
		return err
	}
	s.shared = shared[0]
	si := make([]byte, 24)
	binary.BigEndian.PutUint16(si[0:2], uint16(cfg.width))
	binary.BigEndian.PutUint16(si[2:4], uint16(cfg.height))
	nameLen := len(cfg.name)
	if cfg.nameLen != 0 {
		nameLen = cfg.nameLen
	}
	binary.BigEndian.PutUint32(si[20:24], uint32(nameLen))
	if _, err := s.conn.Write(si); err != nil {
		return err
	}
	if cfg.nameLen != 0 {
		return nil
	}
	if _, err := s.conn.Write(cfg.name); err != nil {
		return err
	}
	pf := make([]byte, 20)
	if _, err := io.ReadFull(s.conn, pf); err != nil {
		return err
	}
	s.pixelFormat = pf
	eh := make([]byte, 4)
	if _, err := io.ReadFull(s.conn, eh); err != nil {
		return err
	}
	n := int(binary.BigEndian.Uint16(eh[2:4]))
	eb := make([]byte, 4*n)
	if _, err := io.ReadFull(s.conn, eb); err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		s.encodings = append(s.encodings, int32(binary.BigEndian.Uint32(eb[4*i:])))
	}
	return nil
}

// readClient parses client messages after the handshake.
func (s *fakeServer) readClient() {
	defer close(s.msgs)
	sizes := map[byte]int{3: 9, 4: 7, 5: 5}
	var typ [1]byte
	for {
		if _, err := io.ReadFull(s.conn, typ[:]); err != nil {
			return
		}
		n, ok := sizes[typ[0]]
		if !ok {
			return
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(s.conn, body); err != nil {
			return
		}
		s.msgs <- clientMsg{typ: typ[0], body: body}
	}
}

// next waits for the next client message of type typ, skipping others.
func (s *fakeServer) next(t *testing.T, typ byte) clientMsg {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case m, ok := <-s.msgs:
			if !ok {
				t.Fatalf("client connection ended waiting for message %d", typ)
			}
			if m.typ == typ {
				return m
			}
		case <-timeout:
			t.Fatalf("no client message %d", typ)
		}
	}
}

func (s *fakeServer) send(t *testing.T, b []byte) {
	t.Helper()
	if _, err := s.conn.Write(b); err != nil {
		t.Fatalf("fake server write: %v", err)
	}
}

func rectHeader(x, y, w, h int, enc int32) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint16(b[0:2], uint16(x))
	binary.BigEndian.PutUint16(b[2:4], uint16(y))
	binary.BigEndian.PutUint16(b[4:6], uint16(w))
	binary.BigEndian.PutUint16(b[6:8], uint16(h))
	binary.BigEndian.PutUint32(b[8:12], uint32(enc))
	return b
}

// pixel is the test colour at (x, y) for a given generation.
func pixel(x, y, gen int) (r, g, b byte) { return byte(x * 10), byte(y * 10), byte(gen) }

func rawRect(x, y, w, h, gen int) []byte {
	b := rectHeader(x, y, w, h, EncodingRaw)
	for yy := y; yy < y+h; yy++ {
		for xx := x; xx < x+w; xx++ {
			r, g, bl := pixel(xx, yy, gen)
			b = append(b, bl, g, r, 0) // little-endian B, G, R, X
		}
	}
	return b
}

func update(rects ...[]byte) []byte {
	b := []byte{0, 0, 0, 0}
	binary.BigEndian.PutUint16(b[2:4], uint16(len(rects)))
	for _, r := range rects {
		b = append(b, r...)
	}
	return b
}

func pointerType(absolute bool) []byte {
	x := 0
	if absolute {
		x = 1
	}
	return rectHeader(x, 0, 0, 0, EncodingPointerTypeChange)
}

func checkImage(t *testing.T, img *image.RGBA, w, h, gen int) {
	t.Helper()
	if img.Bounds().Dx() != w || img.Bounds().Dy() != h {
		t.Fatalf("image %v, want %dx%d", img.Bounds(), w, h)
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r, g, b := pixel(x, y, gen)
			got := img.RGBAAt(x, y)
			if got.R != r || got.G != g || got.B != b || got.A != 0xff {
				t.Fatalf("pixel %d,%d = %v, want %d,%d,%d,255", x, y, got, r, g, b)
			}
		}
	}
}

func TestHandshakeSendsSharedPixelFormatAndEncodings(t *testing.T) {
	c, srv, err := startPair(t, serverConfig{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if srv.shared != 1 {
		t.Errorf("ClientInit shared = %d, want 1", srv.shared)
	}
	wantPF := []byte{0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}
	if !bytes.Equal(srv.pixelFormat, wantPF) {
		t.Errorf("SetPixelFormat = %v, want %v", srv.pixelFormat, wantPF)
	}
	wantEnc := []int32{0, -223, -257}
	if len(srv.encodings) != len(wantEnc) {
		t.Fatalf("SetEncodings = %v, want %v", srv.encodings, wantEnc)
	}
	for i := range wantEnc {
		if srv.encodings[i] != wantEnc[i] {
			t.Fatalf("SetEncodings = %v, want %v", srv.encodings, wantEnc)
		}
	}
	if c.Name() != "test-vm" {
		t.Errorf("Name = %q", c.Name())
	}
	if w, h := c.Size(); w != 4 || h != 3 {
		t.Errorf("Size = %dx%d", w, h)
	}
}

func TestHandshakePicksVNCAuthWhenNoneIsAlsoOffered(t *testing.T) {
	if _, _, err := startPair(t, serverConfig{types: []byte{securityNone, securityVNCAuth}}, Options{}); err != nil {
		t.Fatalf("Handshake: %v", err)
	}
}

func TestScreenshotRoundTrip(t *testing.T) {
	c, srv, err := startPair(t, serverConfig{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		img *image.RGBA
		err error
	}
	got := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		img, err := c.Capture(ctx)
		got <- result{img, err}
	}()
	req := srv.next(t, 3)
	if req.body[0] != 0 {
		t.Errorf("request is incremental")
	}
	if w, h := binary.BigEndian.Uint16(req.body[5:7]), binary.BigEndian.Uint16(req.body[7:9]); w != 4 || h != 3 {
		t.Errorf("request covers %dx%d", w, h)
	}
	// Two updates, the first a pointer report plus the top row, the second
	// the rest, with a bell and cut text in between.
	srv.send(t, update(pointerType(true), rawRect(0, 0, 4, 1, 7)))
	srv.send(t, []byte{2})
	srv.send(t, append([]byte{3, 0, 0, 0, 0, 0, 0, 2}, 'h', 'i'))
	// The first update ended without full coverage, so the client asks again.
	srv.next(t, 3)
	srv.send(t, update(rawRect(0, 1, 2, 2, 7), rawRect(2, 1, 2, 2, 7)))
	r := <-got
	if r.err != nil {
		t.Fatalf("Capture: %v", r.err)
	}
	checkImage(t, r.img, 4, 3, 7)
	if m := c.PointerMode(); m != PointerAbsolute {
		t.Errorf("PointerMode = %v", m)
	}
}

func TestResizeMidUpdateRestartsCoverage(t *testing.T) {
	c, srv, err := startPair(t, serverConfig{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan *image.RGBA, 1)
	errs := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		img, err := c.Capture(ctx)
		errs <- err
		got <- img
	}()
	srv.next(t, 3)
	// Most of the old screen, then a resize in the same update. The old
	// pixels must not count toward the new screen.
	srv.send(t, update(rawRect(0, 0, 4, 2, 1), rectHeader(0, 0, 6, 2, EncodingDesktopSize)))
	req := srv.next(t, 3)
	if w, h := binary.BigEndian.Uint16(req.body[5:7]), binary.BigEndian.Uint16(req.body[7:9]); w != 6 || h != 2 {
		t.Fatalf("request after resize covers %dx%d, want 6x2", w, h)
	}
	srv.send(t, update(rawRect(0, 0, 6, 1, 2)))
	srv.next(t, 3)
	srv.send(t, update(rawRect(0, 1, 6, 1, 2)))
	if err := <-errs; err != nil {
		t.Fatalf("Capture: %v", err)
	}
	checkImage(t, <-got, 6, 2, 2)
}

func TestCaptureDoesNotCompleteOnPartialCoverage(t *testing.T) {
	c, srv, err := startPair(t, serverConfig{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		_, err := c.Capture(ctx)
		errs <- err
	}()
	srv.next(t, 3)
	// The same partial rect twice never covers the screen.
	srv.send(t, update(rawRect(0, 0, 4, 2, 1)))
	srv.next(t, 3)
	srv.send(t, update(rawRect(0, 0, 4, 2, 1)))
	if err := <-errs; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Capture = %v, want deadline exceeded", err)
	}
}

// refusedBeforePayload checks that the client ends the session with
// ErrProtocol promptly after a header the server sends with no payload: a
// client that tried to read or allocate the payload would block on the pipe
// until its read timeout instead.
func refusedBeforePayload(t *testing.T, header []byte) {
	t.Helper()
	opts := Options{ReadTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second}
	c, srv, err := startPair(t, serverConfig{}, opts)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	srv.send(t, header)
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("client still reading after an oversized header")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("refusal took %v", time.Since(start))
	}
	if err := c.Err(); !errors.Is(err, ErrProtocol) {
		t.Fatalf("Err = %v, want ErrProtocol", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.Capture(ctx); !errors.Is(err, ErrProtocol) {
		t.Fatalf("Capture after refusal = %v", err)
	}
}

func TestUnknownEncodingRefused(t *testing.T) {
	refusedBeforePayload(t, update(rectHeader(0, 0, 4, 3, 16))) // ZRLE, never requested
}

func TestOversizedRectRefusedBeforeAllocation(t *testing.T) {
	refusedBeforePayload(t, update(rectHeader(0, 0, 4096, 4096, EncodingRaw)))
}

func TestRectOutsideFramebufferRefused(t *testing.T) {
	refusedBeforePayload(t, update(rectHeader(3, 2, 2, 2, EncodingRaw)))
}

func TestOversizedDesktopSizeRefused(t *testing.T) {
	refusedBeforePayload(t, update(rectHeader(0, 0, MaxDimension+1, 10, EncodingDesktopSize)))
}

func TestZeroDesktopSizeRefused(t *testing.T) {
	refusedBeforePayload(t, update(rectHeader(0, 0, 0, 10, EncodingDesktopSize)))
}

func TestOversizedCutTextRefused(t *testing.T) {
	refusedBeforePayload(t, []byte{3, 0, 0, 0, 0xff, 0xff, 0xff, 0xff})
}

func TestUnknownMessageTypeRefused(t *testing.T) {
	refusedBeforePayload(t, []byte{99})
}

func TestColourMapRefused(t *testing.T) {
	refusedBeforePayload(t, []byte{1})
}

func TestLongNameRefusedBeforeAllocation(t *testing.T) {
	start := time.Now()
	_, _, err := startPair(t, serverConfig{nameLen: MaxNameLen + 1}, Options{})
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("Handshake = %v, want ErrProtocol", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("refusal took %v, so the client waited for name bytes", time.Since(start))
	}
}

func TestServerInitOversizedFramebufferRefused(t *testing.T) {
	_, _, err := startPair(t, serverConfig{width: MaxDimension + 1, height: 10}, Options{})
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("Handshake = %v, want ErrProtocol", err)
	}
}

func TestSecurityNoneRefused(t *testing.T) {
	cconn, sconn := net.Pipe()
	defer sconn.Close()
	go func() {
		_, _ = sconn.Write([]byte("RFB 003.008\n"))
		_, _ = io.ReadFull(sconn, make([]byte, 12))
		_, _ = sconn.Write([]byte{1, securityNone})
	}()
	_, err := Handshake(context.Background(), cconn, testPassword, Options{})
	if !errors.Is(err, ErrSecurityNone) {
		t.Fatalf("Handshake = %v, want ErrSecurityNone", err)
	}
}

func TestNoVNCAuthRefused(t *testing.T) {
	cconn, sconn := net.Pipe()
	defer sconn.Close()
	go func() {
		_, _ = sconn.Write([]byte("RFB 003.008\n"))
		_, _ = io.ReadFull(sconn, make([]byte, 12))
		_, _ = sconn.Write([]byte{1, 19}) // VeNCrypt only
	}()
	_, err := Handshake(context.Background(), cconn, testPassword, Options{})
	if !errors.Is(err, ErrNoVNCAuth) {
		t.Fatalf("Handshake = %v, want ErrNoVNCAuth", err)
	}
}

func TestOldVersionRefused(t *testing.T) {
	_, _, err := startPair(t, serverConfig{version: "RFB 003.003\n"}, Options{})
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("Handshake = %v, want ErrProtocol", err)
	}
}

func TestAuthFailure(t *testing.T) {
	_, _, err := startPair(t, serverConfig{failAuth: true}, Options{})
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("Handshake = %v, want ErrAuthFailed", err)
	}
	if strings.Contains(err.Error(), "bad password") {
		t.Errorf("error echoes the server's reason: %v", err)
	}
}

func TestWrongPasswordFailsAuth(t *testing.T) {
	_, _, err := startPair(t, serverConfig{password: "another"}, Options{})
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("Handshake = %v, want ErrAuthFailed", err)
	}
}

func TestEmptyPasswordRefusedBeforeReading(t *testing.T) {
	cconn, sconn := net.Pipe()
	defer sconn.Close()
	if _, err := Handshake(context.Background(), cconn, "", Options{}); !errors.Is(err, ErrNoPassword) {
		t.Fatalf("Handshake = %v, want ErrNoPassword", err)
	}
}

func TestHandshakeDeadline(t *testing.T) {
	cconn, sconn := net.Pipe()
	defer sconn.Close()
	// The server never speaks.
	start := time.Now()
	_, err := Handshake(context.Background(), cconn, testPassword, Options{HandshakeTimeout: 100 * time.Millisecond})
	if err == nil {
		t.Fatal("Handshake succeeded against a silent server")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("Handshake took %v", time.Since(start))
	}
}

func TestHandshakeContextCancel(t *testing.T) {
	cconn, sconn := net.Pipe()
	defer sconn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := Handshake(ctx, cconn, testPassword, Options{HandshakeTimeout: 5 * time.Second})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Handshake = %v, want context.Canceled", err)
	}
}

func TestErrorsNeverCarryThePassword(t *testing.T) {
	var errs []error
	_, _, err := startPair(t, serverConfig{failAuth: true}, Options{})
	errs = append(errs, err)
	_, _, err = startPair(t, serverConfig{nameLen: 999}, Options{})
	errs = append(errs, err)
	for _, e := range errs {
		if e == nil {
			t.Fatal("expected an error")
		}
		if strings.Contains(e.Error(), testPassword) || strings.Contains(e.Error(), testPassword[:8]) {
			t.Fatalf("error carries the password: %v", e)
		}
	}
}

func TestPointerModeTrackedAcrossChangeRects(t *testing.T) {
	c, srv, err := startPair(t, serverConfig{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if m := c.PointerMode(); m != PointerUnknown {
		t.Fatalf("PointerMode before any report = %v", m)
	}
	if err := c.PointerEvent(0, 1, 1); !errors.Is(err, ErrPointerNotAbsolute) {
		t.Fatalf("PointerEvent with unknown mode = %v", err)
	}

	srv.send(t, update(pointerType(true)))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if m, err := c.WaitPointerMode(ctx); err != nil || m != PointerAbsolute {
		t.Fatalf("WaitPointerMode = %v, %v", m, err)
	}
	if err := c.PointerEvent(1, 3, 2); err != nil {
		t.Fatalf("PointerEvent absolute: %v", err)
	}
	ev := srv.next(t, 5)
	if ev.body[0] != 1 || binary.BigEndian.Uint16(ev.body[1:3]) != 3 || binary.BigEndian.Uint16(ev.body[3:5]) != 2 {
		t.Fatalf("pointer event body %v", ev.body)
	}
	if err := c.PointerEvent(0, 4, 0); !errors.Is(err, ErrOutOfBounds) {
		t.Fatalf("PointerEvent outside = %v", err)
	}

	// The guest drops its tablet. Once the client has read that report, it
	// sends no further pointer event.
	srv.send(t, update(pointerType(false)))
	// A following update is only read after the flip was processed.
	srv.send(t, []byte{2})
	deadline := time.Now().Add(time.Second)
	for c.PointerMode() != PointerRelative && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if m := c.PointerMode(); m != PointerRelative {
		t.Fatalf("PointerMode after flip = %v", m)
	}
	if err := c.PointerEvent(0, 1, 1); !errors.Is(err, ErrPointerNotAbsolute) {
		t.Fatalf("PointerEvent relative = %v", err)
	}
	_ = c.KeyEvent(true, 0xff0d) // a marker after the refused pointer event
	select {
	case m := <-srv.msgs:
		if m.typ != 4 {
			t.Fatalf("client sent message %d before the marker", m.typ)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no marker")
	}
	select {
	case m := <-srv.msgs:
		t.Fatalf("unexpected client message %d after the marker", m.typ)
	default:
	}

	srv.send(t, update(pointerType(true)))
	deadline = time.Now().Add(time.Second)
	for c.PointerMode() != PointerAbsolute && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if m := c.PointerMode(); m != PointerAbsolute {
		t.Fatalf("PointerMode after second flip = %v", m)
	}
}

func TestPointerTypeOutOfRangeRefused(t *testing.T) {
	refusedBeforePayload(t, update(rectHeader(2, 0, 0, 0, EncodingPointerTypeChange)))
}

func TestWaitPointerModeUnknownWhenNoReport(t *testing.T) {
	c, _, err := startPair(t, serverConfig{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	m, err := c.WaitPointerMode(ctx)
	if m != PointerUnknown || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitPointerMode = %v, %v", m, err)
	}
}

func TestKeyEventWire(t *testing.T) {
	c, srv, err := startPair(t, serverConfig{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.KeyEvent(true, 0xffe3); err != nil {
		t.Fatal(err)
	}
	if err := c.KeyEvent(false, 0xffe3); err != nil {
		t.Fatal(err)
	}
	down, up := srv.next(t, 4), srv.next(t, 4)
	if down.body[0] != 1 || binary.BigEndian.Uint32(down.body[3:7]) != 0xffe3 {
		t.Fatalf("key down body %v", down.body)
	}
	if up.body[0] != 0 || binary.BigEndian.Uint32(up.body[3:7]) != 0xffe3 {
		t.Fatalf("key up body %v", up.body)
	}
}

func TestCloseEndsSession(t *testing.T) {
	c, _, err := startPair(t, serverConfig{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if err := c.KeyEvent(true, 'a'); !errors.Is(err, ErrClosed) {
		t.Fatalf("KeyEvent after Close = %v", err)
	}
	if err := c.PointerEvent(0, 0, 0); !errors.Is(err, ErrClosed) {
		t.Fatalf("PointerEvent after Close = %v", err)
	}
}

func TestIdleTimeoutEndsSession(t *testing.T) {
	c, _, err := startPair(t, serverConfig{}, Options{IdleTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("read loop outlived its idle timeout")
	}
	if c.Err() == nil {
		t.Fatal("no error after idle timeout")
	}
}

// TestReadLoopRacesEventWrites runs the read loop, decoding updates and mode
// reports, alongside concurrent key and pointer writes and captures. It is
// meant for -race.
func TestReadLoopRacesEventWrites(t *testing.T) {
	c, srv, err := startPair(t, serverConfig{width: 16, height: 8}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	srv.send(t, update(pointerType(true)))
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.WaitPointerMode(ctx); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	// The server streams updates; requests and events are drained by
	// readClient into srv.msgs, which a drainer empties.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			rects := [][]byte{rawRect(0, 0, 16, 8, i%200)}
			if i%5 == 0 {
				rects = append(rects, pointerType(i%10 == 0))
			}
			if _, err := srv.conn.Write(update(rects...)); err != nil {
				return
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			case _, ok := <-srv.msgs:
				if !ok {
					return
				}
			}
		}
	}()
	var writers sync.WaitGroup
	for g := 0; g < 4; g++ {
		writers.Add(1)
		go func(g int) {
			defer writers.Done()
			for i := 0; i < 200; i++ {
				switch g {
				case 0:
					_ = c.KeyEvent(i%2 == 0, 'a')
				case 1:
					err := c.PointerEvent(uint8(i%2), i%16, i%8)
					if err != nil && !errors.Is(err, ErrPointerNotAbsolute) {
						t.Errorf("PointerEvent: %v", err)
						return
					}
				case 2:
					_ = c.PointerMode()
					_, _ = c.Size()
				case 3:
					if i%40 == 0 {
						cctx, ccancel := context.WithTimeout(context.Background(), time.Second)
						if _, err := c.Capture(cctx); err != nil {
							t.Errorf("Capture: %v", err)
						}
						ccancel()
					}
				}
			}
		}(g)
	}
	writers.Wait()
	close(stop)
	_ = c.Close()
	_ = srv.conn.Close()
	wg.Wait()
}
