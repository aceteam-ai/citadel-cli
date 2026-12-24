package cdppipe

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// client is one WebSocket connection and the CDP session it owns.
type client struct {
	session string // set once by the broker's read loop, before any use

	mu     sync.Mutex
	queue  [][]byte
	queued int
	closed bool
	wake   chan struct{}
}

func newClient() *client { return &client{wake: make(chan struct{}, 1)} }

func (c *client) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// enqueue never blocks the broker's read loop; false means c fell too far
// behind and must be dropped.
func (c *client) enqueue(msg []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.queued+len(msg) > maxQueuedBytes {
		return false
	}
	c.queue = append(c.queue, msg)
	c.queued += len(msg)
	c.signal()
	return true
}

func (c *client) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.signal()
}

// next returns the next queued message, or false once c is closed and drained.
func (c *client) next() ([]byte, bool) {
	for {
		c.mu.Lock()
		if len(c.queue) > 0 {
			msg := c.queue[0]
			c.queue[0] = nil
			c.queue = c.queue[1:]
			c.queued -= len(msg)
			c.mu.Unlock()
			return msg, true
		}
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return nil, false
		}
		<-c.wake
	}
}

// serveSession opens a CDP session with method and bridges it to a WebSocket.
func (b *Broker) serveSession(w http.ResponseWriter, r *http.Request, method string, params map[string]any) {
	c := newClient()
	defer func() {
		b.mu.Lock()
		b.dropLocked(c)
		session := c.session
		b.mu.Unlock()
		if session != "" {
			_, _ = b.call(context.Background(), "Target.detachFromTarget", map[string]any{"sessionId": session}, nil)
		}
	}()
	if _, err := b.call(r.Context(), method, params, c); err != nil {
		http.Error(w, "no such target", http.StatusNotFound)
		return
	}
	up := websocket.Upgrader{}
	ws, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(maxMessageBytes)
	go func() {
		defer ws.Close()
		for {
			msg, ok := c.next()
			if !ok || ws.WriteMessage(websocket.TextMessage, msg) != nil {
				return
			}
		}
	}()
	for {
		_, msg, err := ws.ReadMessage()
		if err != nil || b.forward(c, msg) != nil {
			return
		}
	}
}

// memListener hands the broker's HTTP server in-memory connections.
type memListener struct{ b *Broker }

func (l memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.b.conns:
		return c, nil
	case <-l.b.done:
		return nil, net.ErrClosed
	}
}
func (l memListener) Close() error   { return nil }
func (l memListener) Addr() net.Addr { return &net.UnixAddr{Name: "cdppipe", Net: "unix"} }

// DialContext reaches a broker when addr's port is a handle, and dials TCP
// otherwise. A handle never falls back to TCP.
func DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if _, port, err := net.SplitHostPort(addr); err == nil {
		if n, err := strconv.Atoi(port); err == nil && IsHandle(n) {
			v, ok := brokers.Load(n)
			if !ok {
				return nil, ErrClosed
			}
			b := v.(*Broker)
			near, far := net.Pipe()
			select {
			case b.conns <- far:
				return near, nil
			case <-b.done:
				return nil, ErrClosed
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext(ctx, network, addr)
}

// Transport is an HTTP transport for CDP endpoints that also reaches brokers.
func Transport() *http.Transport {
	return &http.Transport{DialContext: DialContext, MaxIdleConns: 100, IdleConnTimeout: 90 * time.Second}
}

// Dialer is the default WebSocket dialer, extended to reach brokers.
func Dialer() *websocket.Dialer {
	d := *websocket.DefaultDialer
	d.NetDialContext = DialContext
	return &d
}
