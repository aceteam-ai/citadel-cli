package acpclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Errors a caller can match.
var (
	// ErrClosed means the stream ended (or failed) before the call completed.
	ErrClosed = errors.New("acp stream closed")
	// ErrTooLarge means a message to send would exceed MaxLineBytes.
	ErrTooLarge = errors.New("acp message exceeds the line limit")
)

// Refusal is why an inbound line or message was refused. A refusal never stops
// the client.
type Refusal string

// Refusals.
const (
	RefusedOversized       Refusal = "oversized"
	RefusedMalformed       Refusal = "malformed"
	RefusedUnknownResponse Refusal = "unknown_response"
	RefusedUnknownMethod   Refusal = "unknown_method"
	RefusedBusy            Refusal = "busy"
)

// Handler receives what the agent sends unprompted. Notification is called in
// arrival order from the reader goroutine, so a slow handler applies
// backpressure to the stream instead of growing a queue. Request runs on its
// own goroutine (at most MaxInflightRequests at once); returning a non-nil
// *RPCError answers with that error.
type Handler interface {
	Notification(method string, params json.RawMessage)
	Request(ctx context.Context, method string, params json.RawMessage) (any, *RPCError)
}

// Options configures a Client.
type Options struct {
	Handler Handler
	// OnRefused is told of every refused line or message, from the reader
	// goroutine. It must not block for long.
	OnRefused func(Refusal)
	// MaxLine overrides MaxLineBytes downward (tests); zero means MaxLineBytes.
	MaxLine int
	// Abort, when set, is called to unblock a write that has stopped making
	// progress (a peer that no longer reads): it should close the writer. It is
	// called when the context of a Call, a Notify or a reply expires while its
	// write is still blocked, and may be called more than once.
	Abort func()
	// ReplyTimeout and NotifyTimeout override how long a reply to an agent
	// request, and a notification or bounded reply, may wait for the peer to
	// read before the writer is aborted. Zero means the defaults.
	ReplyTimeout, NotifyTimeout time.Duration
}

// Bounds on writes. A write that waits longer than this for the peer to read
// is abandoned and the writer aborted.
const (
	// maxIDBytes caps an inbound id that is echoed back.
	maxIDBytes = 256
)

const (
	defaultReplyTimeout  = 10 * time.Second
	defaultNotifyTimeout = 2 * time.Second
)

// Client is one end of an ACP stdio connection.
type Client struct {
	r       io.Reader
	w       io.Writer
	h       Handler
	refused func(Refusal)
	maxLine int

	// wlock serializes writes. It is a channel, not a mutex, so that a waiter
	// can give up when its context ends.
	wlock chan struct{}
	abort func()

	replyTimeout, notifyTimeout time.Duration

	nextID atomic.Int64
	pmu    sync.Mutex
	pend   map[string]chan *envelope

	slots chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	err    error

	statsMu sync.Mutex
	stats   map[Refusal]int
}

type envelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// New returns a Client over r (the agent's stdout) and w (the agent's stdin).
// Nothing is read until Start.
func New(r io.Reader, w io.Writer, o Options) *Client {
	max := o.MaxLine
	if max <= 0 || max > MaxLineBytes {
		max = MaxLineBytes
	}
	return &Client{
		r: r, w: w, h: o.Handler, refused: o.OnRefused, maxLine: max,
		wlock: make(chan struct{}, 1), abort: o.Abort,
		replyTimeout: orDefault(o.ReplyTimeout, defaultReplyTimeout), notifyTimeout: orDefault(o.NotifyTimeout, defaultNotifyTimeout),
		pend: map[string]chan *envelope{}, slots: make(chan struct{}, MaxInflightRequests),
		done: make(chan struct{}), stats: map[Refusal]int{},
	}
}

// Start begins reading. The context bounds the handler goroutines; the read
// loop itself ends when the stream does.
func (c *Client) Start(ctx context.Context) {
	c.ctx, c.cancel = context.WithCancel(ctx)
	go c.readLoop()
}

// Done is closed when the stream has ended.
func (c *Client) Done() <-chan struct{} { return c.done }

// Err is why the stream ended (io.EOF for a clean end); nil before Done.
func (c *Client) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// Refusals returns a copy of the per-kind refusal counts.
func (c *Client) Refusals() map[Refusal]int {
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	out := make(map[Refusal]int, len(c.stats))
	for k, v := range c.stats {
		out[k] = v
	}
	return out
}

func (c *Client) refuse(r Refusal) {
	c.statsMu.Lock()
	c.stats[r]++
	c.statsMu.Unlock()
	if c.refused != nil {
		c.refused(r)
	}
}

func (c *Client) finish(err error) {
	c.err = err
	if c.cancel != nil {
		c.cancel()
	}
	close(c.done)
}

// readLoop reads newline-delimited messages. A line is never buffered past
// maxLine: once it is over the cap the rest of it is read and thrown away up to
// the newline, and the next line is processed normally.
func (c *Client) readLoop() {
	br := bufio.NewReaderSize(c.r, 64*1024)
	var line []byte
	over := false
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 && !over {
			if len(line)+len(chunk) > c.maxLine+1 { // +1: the newline itself
				over, line = true, line[:0]
			} else {
				line = append(line, chunk...)
			}
		}
		switch {
		case err == nil:
			if over {
				c.refuse(RefusedOversized)
				over = false
			} else {
				c.dispatch(bytes.TrimRight(line, "\r\n"))
			}
			line = line[:0]
		case errors.Is(err, bufio.ErrBufferFull):
			// More of the same line; keep going without dispatching.
		default:
			if over {
				c.refuse(RefusedOversized)
			}
			c.finish(err)
			return
		}
	}
}

func (c *Client) dispatch(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	var e envelope
	if err := json.Unmarshal(line, &e); err != nil || e.JSONRPC != JSONRPCVersion {
		c.refuse(RefusedMalformed)
		return
	}
	hasID := len(e.ID) > 0 && string(e.ID) != "null"
	switch {
	case e.Method != "" && hasID:
		if !validID(e.ID) {
			// An id that is too long or not a string or number is never echoed.
			c.refuse(RefusedMalformed)
			c.replyBounded(errorReply(json.RawMessage("null"), &RPCError{Code: CodeInvalidRequest, Message: "invalid id"}))
			return
		}
		c.handleRequest(&e)
	case e.Method != "":
		if c.h != nil {
			c.h.Notification(e.Method, e.Params)
		}
	case hasID && (e.Result != nil || e.Error != nil):
		c.pmu.Lock()
		ch, ok := c.pend[string(bytes.TrimSpace(e.ID))]
		if ok {
			delete(c.pend, string(bytes.TrimSpace(e.ID)))
		}
		c.pmu.Unlock()
		if !ok {
			c.refuse(RefusedUnknownResponse)
			return
		}
		ch <- &e
	default:
		c.refuse(RefusedMalformed)
	}
}

// validID accepts a JSON string or number id of bounded size.
func validID(id json.RawMessage) bool {
	if len(id) == 0 || len(id) > maxIDBytes {
		return false
	}
	switch c := id[0]; {
	case c == '"', c == '-', c >= '0' && c <= '9':
		return true
	}
	return false
}

// replyBounded writes a reply that must not hold up the reader for long.
func (c *Client) replyBounded(msg any) {
	ctx, cancel := context.WithTimeout(c.baseCtx(), c.notifyTimeout)
	defer cancel()
	_ = c.write(ctx, msg)
}

func (c *Client) baseCtx() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

func (c *Client) handleRequest(e *envelope) {
	id := append(json.RawMessage(nil), e.ID...)
	select {
	case c.slots <- struct{}{}:
	default:
		c.refuse(RefusedBusy)
		c.replyBounded(errorReply(id, &RPCError{Code: CodeBusy, Message: "too many requests in flight"}))
		return
	}
	method, params := e.Method, append(json.RawMessage(nil), e.Params...)
	go func() {
		defer func() { <-c.slots }()
		send := func(msg any) {
			ctx, cancel := context.WithTimeout(c.baseCtx(), c.replyTimeout)
			defer cancel()
			_ = c.write(ctx, msg)
		}
		if c.h == nil {
			c.refuse(RefusedUnknownMethod)
			send(errorReply(id, &RPCError{Code: CodeMethodNotFound, Message: "method not found"}))
			return
		}
		result, rerr := c.h.Request(c.ctx, method, params)
		if rerr != nil {
			if rerr.Code == CodeMethodNotFound {
				c.refuse(RefusedUnknownMethod)
			}
			send(errorReply(id, rerr))
			return
		}
		raw, err := json.Marshal(result)
		if err != nil {
			send(errorReply(id, &RPCError{Code: CodeInternalError, Message: "result could not be encoded"}))
			return
		}
		send(replyEnvelope{JSONRPC: JSONRPCVersion, ID: id, Result: raw})
	}()
}

type replyEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

func errorReply(id json.RawMessage, e *RPCError) replyEnvelope {
	return replyEnvelope{JSONRPC: JSONRPCVersion, ID: id, Error: e}
}

// write encodes one message and writes it with its newline in a single Write.
// It waits for the write lock and for the peer to read only as long as ctx
// lives. The abort is armed before the lock wait, so it fires whenever ctx ends
// before the write has finished, whether the write was blocked in Write (the
// peer stopped reading) or still waiting for the lock behind a blocked writer
// (writes are stuck). Either way the writer is aborted so the holder is
// released, and the abandoned write returns ctx's error.
func (c *Client) write(ctx context.Context, msg any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(b) > c.maxLine {
		return ErrTooLarge
	}
	b = append(b, '\n')
	select {
	case <-c.done:
		return ErrClosed
	default:
	}
	// Armed before the lock wait: a deadline that passes while another write
	// holds the lock means writes are stuck, and the writer is aborted so the
	// holder is released too.
	if c.abort != nil {
		stop := context.AfterFunc(ctx, c.abort)
		defer stop()
	}
	select {
	case c.wlock <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return ErrClosed
	}
	defer func() { <-c.wlock }()
	select {
	case <-c.done:
		return ErrClosed
	default:
	}
	_, err = c.w.Write(b)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Notify sends a notification. It gives up after a short deadline if the peer
// is not reading; it never waits on a stuck write indefinitely.
func (c *Client) Notify(method string, params any) error {
	ctx, cancel := context.WithTimeout(c.baseCtx(), c.notifyTimeout)
	defer cancel()
	return c.write(ctx, struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{JSONRPCVersion, method, params})
}

// Call sends a request and waits for its response, the context, or the end of
// the stream. result may be nil. An error response is returned as *RPCError.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	id := strconv.FormatInt(c.nextID.Add(1), 10)
	ch := make(chan *envelope, 1)
	c.pmu.Lock()
	c.pend[id] = ch
	c.pmu.Unlock()
	drop := func() {
		c.pmu.Lock()
		delete(c.pend, id)
		c.pmu.Unlock()
	}
	err := c.write(ctx, struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  any             `json:"params,omitempty"`
	}{JSONRPCVersion, json.RawMessage(id), method, params})
	if err != nil {
		drop()
		return err
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if result != nil && resp.Result != nil {
			if err := json.Unmarshal(resp.Result, result); err != nil {
				return &RPCError{Code: CodeInvalidParams, Message: "response result is not valid"}
			}
		}
		return nil
	case <-ctx.Done():
		drop()
		return ctx.Err()
	case <-c.done:
		drop()
		// A response that raced the end of the stream still counts.
		select {
		case resp := <-ch:
			if resp.Error != nil {
				return resp.Error
			}
			if result != nil && resp.Result != nil {
				_ = json.Unmarshal(resp.Result, result)
			}
			return nil
		default:
		}
		return ErrClosed
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}
