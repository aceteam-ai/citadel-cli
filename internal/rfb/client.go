// Package rfb is a small RFB 3.8 client for the VM console proxy (#1601,
// docs/vm-console-proxy.md section 4). It speaks only what a QEMU VNC server
// behind the Proxmox vncproxy needs: VNC Authentication, a shared session,
// one fixed 32 bpp pixel format, and the Raw, DesktopSize and
// PointerTypeChange encodings. Everything the server sends is untrusted:
// every rect is bounds-checked before its bytes are read, the framebuffer is
// capped at MaxDimension on each side, the desktop name at MaxNameLen, and
// every read carries a deadline.
//
// The transport is anything with deadlines (a net.Conn, or the websocket
// adapter a later slice builds), so the client is testable without a
// websocket. Handshake owns session setup; after it returns, a read loop owns
// all reads, and the event and request methods serialize all writes.
//
// The client never formats the VNC password, or anything the server sends
// except numbers, into an error.
package rfb

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"sync"
	"time"

	"github.com/aceteam-ai/citadel-cli/internal/vncdes"
)

// Transport is the byte stream the client runs over.
type Transport interface {
	io.ReadWriteCloser
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

// Limits on what the server may send.
const (
	// MaxDimension bounds the framebuffer width and height, so a rect's
	// payload is at most MaxDimension*MaxDimension*4 bytes.
	MaxDimension = 4096
	// MaxNameLen bounds the desktop name in ServerInit.
	MaxNameLen = 256
	// maxReasonLen bounds a failure reason string, which is read and
	// discarded, never echoed.
	maxReasonLen = 1024
	// maxCutTextLen bounds ServerCutText, which is read and discarded.
	maxCutTextLen = 1 << 20
)

// Encodings the client lists in SetEncodings, and the only ones it accepts.
const (
	EncodingRaw               int32 = 0
	EncodingDesktopSize       int32 = -223
	EncodingPointerTypeChange int32 = -257
)

const (
	securityNone    = 1
	securityVNCAuth = 2
)

// Default timeouts. Options fields left zero take these.
const (
	DefaultHandshakeTimeout = 4500 * time.Millisecond
	DefaultIdleTimeout      = 30 * time.Second
	DefaultReadTimeout      = 10 * time.Second
	DefaultWriteTimeout     = 5 * time.Second
)

var (
	// ErrProtocol is a malformed, oversized or unexpected server message.
	ErrProtocol = errors.New("rfb: protocol error")
	// ErrSecurityNone means the server offered only security type None. A
	// console that asks for no auth is not the session vncproxy promised.
	ErrSecurityNone = errors.New("rfb: server offered no authentication")
	// ErrNoVNCAuth means the server did not offer VNC Authentication.
	ErrNoVNCAuth = errors.New("rfb: server did not offer VNC authentication")
	// ErrAuthFailed means SecurityResult reported failure. On the vncproxy
	// path this usually means another console opener replaced the
	// per-display password; the caller may retry with a fresh password.
	ErrAuthFailed = errors.New("rfb: VNC authentication failed")
	// ErrNoPassword is returned before any byte is read when the password
	// is empty.
	ErrNoPassword = errors.New("rfb: no VNC password")
	// ErrClosed is returned once the session is closed.
	ErrClosed = errors.New("rfb: session closed")
	// ErrPointerNotAbsolute refuses a pointer event unless the server's
	// latest PointerTypeChange report said absolute. A relative-mode event
	// would be taken as a delta, which is a guess.
	ErrPointerNotAbsolute = errors.New("rfb: pointer is not in absolute mode")
	// ErrOutOfBounds refuses a pointer coordinate outside the framebuffer.
	ErrOutOfBounds = errors.New("rfb: coordinate outside the framebuffer")
)

// PointerMode is the server's latest pointer-type report.
type PointerMode int

const (
	// PointerUnknown means no PointerTypeChange rect has arrived.
	PointerUnknown PointerMode = iota
	PointerRelative
	PointerAbsolute
)

func (m PointerMode) String() string {
	switch m {
	case PointerRelative:
		return "relative"
	case PointerAbsolute:
		return "absolute"
	default:
		return "unknown"
	}
}

// Options tunes the client's deadlines. Zero fields take the defaults.
type Options struct {
	// HandshakeTimeout bounds Handshake when its context has no deadline.
	HandshakeTimeout time.Duration
	// IdleTimeout bounds the wait for the next server message. An idle
	// server is normal, so this is generous; the session ends when it
	// passes.
	IdleTimeout time.Duration
	// ReadTimeout bounds each read inside a message.
	ReadTimeout time.Duration
	// WriteTimeout bounds each client message write.
	WriteTimeout time.Duration
}

func (o Options) withDefaults() Options {
	if o.HandshakeTimeout <= 0 {
		o.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = DefaultIdleTimeout
	}
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = DefaultReadTimeout
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = DefaultWriteTimeout
	}
	return o
}

// Client is one RFB session. Its methods are safe for concurrent use.
type Client struct {
	t    Transport
	br   *bufio.Reader
	opts Options

	// wmu serializes writes. Lock order: mu before wmu.
	wmu sync.Mutex

	mu      sync.Mutex
	name    string
	width   int
	height  int
	fb      []byte   // RGBA, width*height*4
	cov     []uint64 // coverage bitset since the last resetCoverage
	covered int
	mode    PointerMode
	// modeReports counts PointerTypeChange rects processed.
	modeReports uint64
	// updates counts FramebufferUpdate messages that carried pixels or a
	// resize; resizes counts DesktopSize rects.
	updates uint64
	resizes uint64
	err     error
	closing bool
	changed chan struct{}

	done      chan struct{}
	closeOnce sync.Once
}

// Handshake runs the RFB 3.8 handshake with VNC Authentication over t, sets
// the client's pixel format and encodings, and starts the read loop. It
// owns t from the call: on any failure t is closed. The whole handshake is
// bounded by ctx's deadline, or by opts.HandshakeTimeout when ctx has none.
func Handshake(ctx context.Context, t Transport, password string, opts Options) (*Client, error) {
	opts = opts.withDefaults()
	if password == "" {
		_ = t.Close()
		return nil, ErrNoPassword
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(opts.HandshakeTimeout)
	}
	_ = t.SetReadDeadline(deadline)
	_ = t.SetWriteDeadline(deadline)
	stop := context.AfterFunc(ctx, func() {
		past := time.Unix(1, 0)
		_ = t.SetReadDeadline(past)
		_ = t.SetWriteDeadline(past)
	})

	c := &Client{
		t:       t,
		br:      bufio.NewReaderSize(t, 64*1024),
		opts:    opts,
		changed: make(chan struct{}),
		done:    make(chan struct{}),
	}
	err := c.handshake(password)
	stopped := stop()
	if err == nil && !stopped {
		// ctx ended during the handshake: the deadlines are in the past
		// even if the last read happened to complete.
		err = ctx.Err()
	}
	if err != nil {
		_ = t.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("rfb: handshake: %w", ctxErr)
		}
		return nil, err
	}
	_ = t.SetReadDeadline(time.Time{})
	_ = t.SetWriteDeadline(time.Time{})
	go c.readLoop()
	return c, nil
}

func (c *Client) handshake(password string) error {
	// ProtocolVersion.
	var ver [12]byte
	if _, err := io.ReadFull(c.br, ver[:]); err != nil {
		return fmt.Errorf("rfb: read version: %w", err)
	}
	major, minor, ok := parseVersion(ver)
	if !ok {
		return fmt.Errorf("%w: bad version string", ErrProtocol)
	}
	if major != 3 || minor < 8 {
		return fmt.Errorf("%w: server version %d.%d is older than 3.8", ErrProtocol, major, minor)
	}
	if _, err := c.t.Write([]byte("RFB 003.008\n")); err != nil {
		return fmt.Errorf("rfb: write version: %w", err)
	}

	// Security types.
	n, err := c.br.ReadByte()
	if err != nil {
		return fmt.Errorf("rfb: read security types: %w", err)
	}
	if n == 0 {
		// The server refused the connection; its reason is read and
		// dropped, never echoed.
		if err := c.discardReason(); err != nil {
			return err
		}
		return fmt.Errorf("%w: server refused the connection", ErrProtocol)
	}
	types := make([]byte, n)
	if _, err := io.ReadFull(c.br, types); err != nil {
		return fmt.Errorf("rfb: read security types: %w", err)
	}
	var vncAuth, none bool
	for _, st := range types {
		switch st {
		case securityVNCAuth:
			vncAuth = true
		case securityNone:
			none = true
		}
	}
	if !vncAuth {
		if none && len(types) == 1 {
			return ErrSecurityNone
		}
		return ErrNoVNCAuth
	}
	if _, err := c.t.Write([]byte{securityVNCAuth}); err != nil {
		return fmt.Errorf("rfb: write security type: %w", err)
	}

	// VNC Authentication: DES of the 16-byte challenge.
	var challenge [16]byte
	if _, err := io.ReadFull(c.br, challenge[:]); err != nil {
		return fmt.Errorf("rfb: read challenge: %w", err)
	}
	response, err := authResponse(password, challenge)
	if err != nil {
		return err
	}
	if _, err := c.t.Write(response[:]); err != nil {
		return fmt.Errorf("rfb: write auth response: %w", err)
	}
	var result [4]byte
	if _, err := io.ReadFull(c.br, result[:]); err != nil {
		return fmt.Errorf("rfb: read security result: %w", err)
	}
	if binary.BigEndian.Uint32(result[:]) != 0 {
		// 3.8 sends a reason after a failure; drop it. A short or
		// missing reason does not change the verdict.
		_ = c.discardReason()
		return ErrAuthFailed
	}

	// ClientInit, shared, so a human watching the same console stays
	// connected.
	if _, err := c.t.Write([]byte{1}); err != nil {
		return fmt.Errorf("rfb: write client init: %w", err)
	}

	// ServerInit.
	var si [24]byte
	if _, err := io.ReadFull(c.br, si[:]); err != nil {
		return fmt.Errorf("rfb: read server init: %w", err)
	}
	w := int(binary.BigEndian.Uint16(si[0:2]))
	h := int(binary.BigEndian.Uint16(si[2:4]))
	if err := checkDimensions(w, h); err != nil {
		return err
	}
	nameLen := binary.BigEndian.Uint32(si[20:24])
	if nameLen > MaxNameLen {
		return fmt.Errorf("%w: desktop name of %d bytes exceeds %d", ErrProtocol, nameLen, MaxNameLen)
	}
	name := make([]byte, nameLen)
	if _, err := io.ReadFull(c.br, name); err != nil {
		return fmt.Errorf("rfb: read desktop name: %w", err)
	}
	c.name = string(name)
	c.resizeLocked(w, h)

	if _, err := c.t.Write(setPixelFormatMsg()); err != nil {
		return fmt.Errorf("rfb: write pixel format: %w", err)
	}
	if _, err := c.t.Write(setEncodingsMsg()); err != nil {
		return fmt.Errorf("rfb: write encodings: %w", err)
	}
	return nil
}

// parseVersion reads "RFB xxx.yyy\n" with three decimal digits on each side.
func parseVersion(v [12]byte) (major, minor int, ok bool) {
	if string(v[0:4]) != "RFB " || v[7] != '.' || v[11] != '\n' {
		return 0, 0, false
	}
	digits := func(b []byte) (int, bool) {
		n := 0
		for _, d := range b {
			if d < '0' || d > '9' {
				return 0, false
			}
			n = n*10 + int(d-'0')
		}
		return n, true
	}
	major, ok1 := digits(v[4:7])
	minor, ok2 := digits(v[8:11])
	return major, minor, ok1 && ok2
}

// authResponse encrypts the challenge with the VNC password key: its first 8
// bytes, zero padded, bit-reversed (vncdes owns the quirk).
func authResponse(password string, challenge [16]byte) ([16]byte, error) {
	var out [16]byte
	key := []byte(password)
	block, err := vncdes.NewCipher(key)
	clear(key)
	if err != nil {
		return out, errors.New("rfb: VNC auth cipher unavailable")
	}
	block.Encrypt(out[0:8], challenge[0:8])
	block.Encrypt(out[8:16], challenge[8:16])
	return out, nil
}

func (c *Client) discardReason() error {
	var l [4]byte
	if _, err := io.ReadFull(c.br, l[:]); err != nil {
		return fmt.Errorf("rfb: read reason: %w", err)
	}
	n := binary.BigEndian.Uint32(l[:])
	if n > maxReasonLen {
		return fmt.Errorf("%w: reason of %d bytes exceeds %d", ErrProtocol, n, maxReasonLen)
	}
	if _, err := io.CopyN(io.Discard, c.br, int64(n)); err != nil {
		return fmt.Errorf("rfb: read reason: %w", err)
	}
	return nil
}

func checkDimensions(w, h int) error {
	if w < 1 || h < 1 || w > MaxDimension || h > MaxDimension {
		return fmt.Errorf("%w: framebuffer %dx%d outside 1..%d", ErrProtocol, w, h, MaxDimension)
	}
	return nil
}

// setPixelFormatMsg is 32 bpp, depth 24, little-endian true colour with
// 8-bit channels at shifts 16, 8 and 0, so each pixel arrives as B, G, R, X.
func setPixelFormatMsg() []byte {
	return []byte{
		0, 0, 0, 0, // type 0, padding
		32, 24, 0, 1, // bpp, depth, big-endian flag, true colour
		0, 255, 0, 255, 0, 255, // red, green, blue max
		16, 8, 0, // red, green, blue shift
		0, 0, 0, // padding
	}
}

func setEncodingsMsg() []byte {
	encs := []int32{EncodingRaw, EncodingDesktopSize, EncodingPointerTypeChange}
	b := make([]byte, 4+4*len(encs))
	b[0] = 2
	binary.BigEndian.PutUint16(b[2:4], uint16(len(encs)))
	for i, e := range encs {
		binary.BigEndian.PutUint32(b[4+4*i:], uint32(e))
	}
	return b
}

// resizeLocked replaces the framebuffer and restarts coverage. The caller
// holds mu, or owns c exclusively (during Handshake).
func (c *Client) resizeLocked(w, h int) {
	c.width, c.height = w, h
	c.fb = make([]byte, w*h*4)
	c.cov = make([]uint64, (w*h+63)/64)
	c.covered = 0
}

func (c *Client) resetCoverageLocked() {
	clear(c.cov)
	c.covered = 0
}

func (c *Client) broadcastLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// Name returns the desktop name from ServerInit.
func (c *Client) Name() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.name
}

// Size returns the current framebuffer size.
func (c *Client) Size() (width, height int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.width, c.height
}

// PointerMode returns the latest pointer-type report the read loop has
// processed, or PointerUnknown when none has arrived.
func (c *Client) PointerMode() PointerMode {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mode
}

// Err returns the error that ended the read loop, or nil while it runs.
func (c *Client) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// WaitPointerMode waits until a PointerTypeChange report has arrived and
// returns it. When ctx ends first it returns PointerUnknown and ctx's error:
// a server that does not report its mode is treated as not absolute.
func (c *Client) WaitPointerMode(ctx context.Context) (PointerMode, error) {
	for {
		c.mu.Lock()
		if c.modeReports > 0 {
			m := c.mode
			c.mu.Unlock()
			return m, nil
		}
		if c.err != nil {
			err := c.err
			c.mu.Unlock()
			return PointerUnknown, err
		}
		ch := c.changed
		c.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return PointerUnknown, ctx.Err()
		}
	}
}

// Capture requests a full, non-incremental update and waits until every
// pixel of the framebuffer has been covered once, then returns a copy. A
// resize restarts coverage at the new size. It returns ctx's error when ctx
// ends first.
func (c *Client) Capture(ctx context.Context) (*image.RGBA, error) {
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, err
	}
	c.resetCoverageLocked()
	lastUpdates, lastResizes := c.updates, c.resizes
	w, h := c.width, c.height
	c.mu.Unlock()

	if err := c.requestFull(w, h); err != nil {
		return nil, err
	}
	for {
		c.mu.Lock()
		if c.err != nil {
			err := c.err
			c.mu.Unlock()
			return nil, err
		}
		if c.covered == c.width*c.height {
			img := &image.RGBA{
				Pix:    append([]byte(nil), c.fb...),
				Stride: c.width * 4,
				Rect:   image.Rect(0, 0, c.width, c.height),
			}
			c.mu.Unlock()
			return img, nil
		}
		// An update ended, or the screen resized, without full coverage:
		// ask again for the whole (current) screen.
		again := c.updates != lastUpdates || c.resizes != lastResizes
		lastUpdates, lastResizes = c.updates, c.resizes
		w, h = c.width, c.height
		ch := c.changed
		c.mu.Unlock()

		if again {
			if err := c.requestFull(w, h); err != nil {
				return nil, err
			}
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-c.done:
		}
	}
}

func (c *Client) requestFull(w, h int) error {
	var b [10]byte
	b[0] = 3 // FramebufferUpdateRequest; incremental = 0
	binary.BigEndian.PutUint16(b[6:8], uint16(w))
	binary.BigEndian.PutUint16(b[8:10], uint16(h))
	return c.write(b[:])
}

// KeyEvent sends one key press (down) or release for an X keysym.
func (c *Client) KeyEvent(down bool, keysym uint32) error {
	var b [8]byte
	b[0] = 4
	if down {
		b[1] = 1
	}
	binary.BigEndian.PutUint32(b[4:8], keysym)
	return c.write(b[:])
}

// PointerEvent sends the button mask at framebuffer coordinates (x, y). It
// refuses unless the latest processed pointer-type report is absolute, and
// once the read loop has processed a relative report no further pointer
// event is sent. This is best effort, not atomic: the server can switch
// modes after its last report was read and before it applies this event.
func (c *Client) PointerEvent(buttons uint8, x, y int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	if c.mode != PointerAbsolute {
		return ErrPointerNotAbsolute
	}
	if x < 0 || y < 0 || x >= c.width || y >= c.height {
		return ErrOutOfBounds
	}
	var b [6]byte
	b[0] = 5
	b[1] = buttons
	binary.BigEndian.PutUint16(b[2:4], uint16(x))
	binary.BigEndian.PutUint16(b[4:6], uint16(y))
	return c.write(b[:])
}

func (c *Client) write(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	select {
	case <-c.done:
		return c.loopErr()
	default:
	}
	_ = c.t.SetWriteDeadline(time.Now().Add(c.opts.WriteTimeout))
	if _, err := c.t.Write(b); err != nil {
		select {
		case <-c.done:
			return c.loopErr()
		default:
		}
		return fmt.Errorf("rfb: write: %w", err)
	}
	return nil
}

// loopErr reads the loop's error after done has closed. It does not take mu
// when the caller already holds it, because err is final once done closed.
func (c *Client) loopErr() error {
	if c.err != nil {
		return c.err
	}
	return ErrClosed
}

// Close ends the session and waits for the read loop to stop.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closing = true
		c.mu.Unlock()
		_ = c.t.Close()
	})
	<-c.done
	return nil
}

// Done is closed when the read loop has stopped.
func (c *Client) Done() <-chan struct{} { return c.done }

func (c *Client) readLoop() {
	err := c.readMessages()
	c.mu.Lock()
	if c.closing {
		err = ErrClosed
	}
	c.err = err
	c.broadcastLocked()
	c.mu.Unlock()
	close(c.done)
}

// read fills b under a fresh read deadline of d.
func (c *Client) read(b []byte, d time.Duration) error {
	_ = c.t.SetReadDeadline(time.Now().Add(d))
	if _, err := io.ReadFull(c.br, b); err != nil {
		return fmt.Errorf("rfb: read: %w", err)
	}
	return nil
}

func (c *Client) readMessages() error {
	var typ [1]byte
	for {
		if err := c.read(typ[:], c.opts.IdleTimeout); err != nil {
			return err
		}
		switch typ[0] {
		case 0:
			if err := c.readFramebufferUpdate(); err != nil {
				return err
			}
		case 1:
			return fmt.Errorf("%w: colour map entries in true colour mode", ErrProtocol)
		case 2:
			// Bell: nothing to do.
		case 3:
			var hdr [7]byte
			if err := c.read(hdr[:], c.opts.ReadTimeout); err != nil {
				return err
			}
			n := binary.BigEndian.Uint32(hdr[3:7])
			if n > maxCutTextLen {
				return fmt.Errorf("%w: cut text of %d bytes exceeds %d", ErrProtocol, n, maxCutTextLen)
			}
			_ = c.t.SetReadDeadline(time.Now().Add(c.opts.ReadTimeout))
			if _, err := io.CopyN(io.Discard, c.br, int64(n)); err != nil {
				return fmt.Errorf("rfb: read: %w", err)
			}
		default:
			return fmt.Errorf("%w: unknown server message type %d", ErrProtocol, typ[0])
		}
	}
}

func (c *Client) readFramebufferUpdate() error {
	var hdr [3]byte
	if err := c.read(hdr[:], c.opts.ReadTimeout); err != nil {
		return err
	}
	nrects := int(binary.BigEndian.Uint16(hdr[1:3]))
	counted := false
	var rh [12]byte
	for i := 0; i < nrects; i++ {
		if err := c.read(rh[:], c.opts.ReadTimeout); err != nil {
			return err
		}
		x := int(binary.BigEndian.Uint16(rh[0:2]))
		y := int(binary.BigEndian.Uint16(rh[2:4]))
		w := int(binary.BigEndian.Uint16(rh[4:6]))
		h := int(binary.BigEndian.Uint16(rh[6:8]))
		enc := int32(binary.BigEndian.Uint32(rh[8:12]))
		switch enc {
		case EncodingRaw:
			if err := c.readRaw(x, y, w, h); err != nil {
				return err
			}
			counted = true
		case EncodingDesktopSize:
			if err := checkDimensions(w, h); err != nil {
				return err
			}
			c.mu.Lock()
			c.resizeLocked(w, h)
			c.resizes++
			c.broadcastLocked()
			c.mu.Unlock()
			counted = true
		case EncodingPointerTypeChange:
			// QEMU sets x to 1 for absolute and 0 for relative.
			var m PointerMode
			switch x {
			case 0:
				m = PointerRelative
			case 1:
				m = PointerAbsolute
			default:
				return fmt.Errorf("%w: pointer type %d", ErrProtocol, x)
			}
			c.mu.Lock()
			c.mode = m
			c.modeReports++
			c.broadcastLocked()
			c.mu.Unlock()
		default:
			return fmt.Errorf("%w: unrequested encoding %d", ErrProtocol, enc)
		}
	}
	if counted {
		c.mu.Lock()
		c.updates++
		c.broadcastLocked()
		c.mu.Unlock()
	}
	return nil
}

// readRaw decodes a Raw rect row by row into the framebuffer. The rect is
// checked against the current framebuffer before any payload byte is read,
// so its size is bounded by MaxDimension on each side.
func (c *Client) readRaw(x, y, w, h int) error {
	c.mu.Lock()
	fbW, fbH := c.width, c.height
	c.mu.Unlock()
	if x+w > fbW || y+h > fbH {
		return fmt.Errorf("%w: rect %dx%d at %d,%d outside %dx%d framebuffer", ErrProtocol, w, h, x, y, fbW, fbH)
	}
	if w == 0 || h == 0 {
		return nil
	}
	row := make([]byte, w*4)
	for r := 0; r < h; r++ {
		if err := c.read(row, c.opts.ReadTimeout); err != nil {
			return err
		}
		c.mu.Lock()
		// Only the read loop resizes, so the framebuffer is still fbW wide.
		off := ((y+r)*fbW + x) * 4
		for i := 0; i < w; i++ {
			p := row[i*4:]
			q := c.fb[off+i*4:]
			q[0], q[1], q[2], q[3] = p[2], p[1], p[0], 0xff
			idx := (y+r)*fbW + x + i
			if bit := uint64(1) << (idx % 64); c.cov[idx/64]&bit == 0 {
				c.cov[idx/64] |= bit
				c.covered++
			}
		}
		c.mu.Unlock()
	}
	return nil
}
