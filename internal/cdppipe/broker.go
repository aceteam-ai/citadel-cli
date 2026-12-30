// Package cdppipe drives a browser launched with --remote-debugging-pipe, so
// the browser opens no TCP automation port (citadel-cli#2597).
//
// A pipe is one channel per browser, but co-browse opens many short CDP
// connections. A Broker owns the pipe and serves the same endpoints a debug
// port would (/json, /json/version, /json/close, /devtools/...) over in-memory
// connections. Each WebSocket gets its own flat CDP session on the pipe, so
// per-connection state (enabled domains, download policy, auto-attach) stays
// separate and ends with the connection, as it does over TCP.
//
// Callers keep addressing a browser by an int "port". A broker's handle is at
// least HandleBase, above every real TCP port: only DialContext here can reach
// it, and a handle whose broker is gone is an error, never a TCP dial.
package cdppipe

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const (
	// HandleBase is the first broker handle. No TCP port can equal a handle.
	HandleBase = 1 << 20
	// maxMessageBytes bounds one CDP message; it exceeds the largest message
	// any co-browse client accepts (the screencast's 64 MiB).
	maxMessageBytes = 96 << 20
	// maxQueuedBytes bounds what one slow client may hold before it is dropped.
	maxQueuedBytes = 2 * maxMessageBytes
	// brokerIDBase keeps the broker's own request ids apart from clients' ids:
	// an error for a finished session comes back without a session id.
	brokerIDBase = 1 << 30
	callTimeout  = 10 * time.Second
)

var (
	// ErrClosed reports a handle whose browser pipe is gone.
	ErrClosed = errors.New("browser automation pipe is closed")

	brokers    sync.Map // int handle -> *Broker
	nextHandle atomic.Int64
)

// IsHandle reports whether port names a broker rather than a TCP port.
func IsHandle(port int) bool { return port >= HandleBase }

// Broker multiplexes one browser's automation pipe.
type Broker struct {
	handle    int
	browserID string
	in, out   net.Conn
	conns     chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
	srv       *http.Server

	writeMu sync.Mutex

	mu       sync.Mutex
	nextID   int64
	pending  map[int64]*pendingCall
	sessions map[string]*client
	// created orders pages newest first, like the browser's own /json list.
	created map[string]int64
	seq     int64
	// discovered closes when the first target discovery has ended. The browser
	// announces every open page before it answers, so created is filled by then.
	discovered chan struct{}
}

type pendingCall struct {
	reply chan callReply
	// attach, when set, owns the session named in the reply. It is registered
	// by the read loop so a detach right behind the reply is not missed.
	attach *client
}

type callReply struct {
	result json.RawMessage
	err    error
}

// New serves the browser behind in (browser to node) and out (node to
// browser). It owns both and closes them with the broker.
func New(in, out net.Conn) *Broker {
	b := &Broker{
		handle:    HandleBase + int(nextHandle.Add(1)),
		browserID: uuid.NewString(),
		in:        in,
		out:       out,
		conns:     make(chan net.Conn),
		done:      make(chan struct{}),
		nextID:    brokerIDBase,
		pending:   map[int64]*pendingCall{},
		sessions:  map[string]*client{},
		created:   map[string]int64{},

		discovered: make(chan struct{}),
	}
	b.srv = &http.Server{Handler: b.routes(), ReadHeaderTimeout: callTimeout}
	brokers.Store(b.handle, b)
	go b.readLoop()
	go func() { _ = b.srv.Serve(memListener{b}) }()
	return b
}

// Handle is the value callers use where they would use a debug port.
func (b *Broker) Handle() int { return b.handle }

// Close ends every client and closes the pipe. A browser exits on its own when
// its automation pipe closes. Idempotent.
func (b *Broker) Close() {
	b.closeOnce.Do(func() {
		brokers.Delete(b.handle)
		close(b.done)
		_ = b.in.Close()
		_ = b.out.Close()
		_ = b.srv.Close()
		b.mu.Lock()
		sessions := b.sessions
		b.sessions = map[string]*client{}
		b.mu.Unlock()
		for _, c := range sessions {
			c.close()
		}
	})
}

// readLoop routes browser messages until the pipe ends. A malformed or
// oversized message loses the framing, so it ends the broker too.
func (b *Broker) readLoop() {
	defer b.Close()
	sc := bufio.NewScanner(b.in)
	sc.Buffer(make([]byte, 64<<10), maxMessageBytes)
	sc.Split(func(data []byte, _ bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, 0); i >= 0 {
			return i + 1, data[:i], nil
		}
		return 0, nil, nil
	})
	// Ask for target events first. This runs beside the loop that reads the
	// answer, so a client can get ahead of it: pages waits for discovered.
	go func() {
		defer close(b.discovered)
		_, _ = b.call(context.Background(), "Target.setDiscoverTargets", map[string]any{"discover": true}, nil)
	}()
	for sc.Scan() {
		if !b.route(sc.Bytes()) {
			return
		}
	}
}

type targetEvent struct {
	SessionID  string `json:"sessionId"`
	TargetID   string `json:"targetId"`
	TargetInfo struct {
		TargetID string `json:"targetId"`
	} `json:"targetInfo"`
}

func (b *Broker) route(raw []byte) bool {
	var msg struct {
		ID        int64           `json:"id"`
		Method    string          `json:"method"`
		SessionID string          `json:"sessionId"`
		Params    json.RawMessage `json:"params"`
		Result    json.RawMessage `json:"result"`
		Error     json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return false
	}
	// Only Target events are read: other events may use the same names for
	// other types (Page.screencastFrame has an integer sessionId).
	var ev targetEvent
	if strings.HasPrefix(msg.Method, "Target.") {
		_ = json.Unmarshal(msg.Params, &ev)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if msg.SessionID == "" {
		switch msg.Method {
		case "Target.targetCreated":
			b.seq++
			b.created[ev.TargetInfo.TargetID] = b.seq
		case "Target.targetDestroyed":
			delete(b.created, ev.TargetID)
		case "Target.detachedFromTarget":
			if c := b.sessions[ev.SessionID]; c != nil {
				b.dropLocked(c)
			}
		case "":
			b.answerLocked(msg.ID, msg.Result, msg.Error)
		}
		return true
	}
	c := b.sessions[msg.SessionID]
	if c == nil {
		return true
	}
	switch msg.Method {
	case "Target.attachedToTarget":
		b.sessions[ev.SessionID] = c // a child session of this client
	case "Target.detachedFromTarget":
		delete(b.sessions, ev.SessionID)
	}
	out := bytes.Clone(raw)
	if msg.SessionID == c.session {
		// The client's own session is implicit on its connection.
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return false
		}
		delete(fields, "sessionId")
		var err error
		if out, err = json.Marshal(fields); err != nil {
			return false
		}
	}
	if !c.enqueue(out) {
		b.dropLocked(c)
	}
	return true
}

func (b *Broker) answerLocked(id int64, result, errBody json.RawMessage) {
	p := b.pending[id]
	if p == nil {
		return
	}
	delete(b.pending, id)
	if len(errBody) != 0 {
		p.reply <- callReply{err: fmt.Errorf("CDP error: %s", errBody)}
		return
	}
	if p.attach != nil {
		var r struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(result, &r) != nil || r.SessionID == "" {
			p.reply <- callReply{err: errors.New("browser returned no session")}
			return
		}
		p.attach.session = r.SessionID
		b.sessions[r.SessionID] = p.attach
	}
	p.reply <- callReply{result: bytes.Clone(result)}
}

// dropLocked forgets every session of c and ends its connection.
func (b *Broker) dropLocked(c *client) {
	for id, owner := range b.sessions {
		if owner == c {
			delete(b.sessions, id)
		}
	}
	c.close()
}

// call sends one browser-level command and waits for its answer.
func (b *Broker) call(ctx context.Context, method string, params map[string]any, attach *client) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	p := &pendingCall{reply: make(chan callReply, 1), attach: attach}
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	b.pending[id] = p
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
	}()
	if params == nil {
		params = map[string]any{}
	}
	raw, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return nil, err
	}
	if err := b.write(raw); err != nil {
		return nil, err
	}
	select {
	case r := <-p.reply:
		return r.result, r.err
	case <-b.done:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// write sends one NUL-terminated message. A failed write may have sent part of
// it, which loses the framing, so it closes the broker.
func (b *Broker) write(raw []byte) error {
	b.writeMu.Lock()
	defer b.writeMu.Unlock()
	_ = b.out.SetWriteDeadline(time.Now().Add(callTimeout))
	if _, err := b.out.Write(append(raw[:len(raw):len(raw)], 0)); err != nil {
		go b.Close()
		return ErrClosed
	}
	return nil
}

// forward sends a client's message under its session.
func (b *Broker) forward(c *client, raw []byte) error {
	var msg struct {
		SessionID string `json:"sessionId"`
	}
	raw = bytes.TrimSpace(raw)
	if err := json.Unmarshal(raw, &msg); err != nil || len(raw) < 3 || raw[0] != '{' {
		return errors.New("invalid CDP message")
	}
	if msg.SessionID != "" {
		b.mu.Lock()
		owned := b.sessions[msg.SessionID] == c
		b.mu.Unlock()
		if !owned {
			return errors.New("CDP session belongs to another connection")
		}
		return b.write(raw)
	}
	id, err := json.Marshal(c.session)
	if err != nil {
		return err
	}
	return b.write(bytes.Join([][]byte{[]byte(`{"sessionId":`), id, []byte(","), raw[1:]}, nil))
}

type targetInfo struct {
	ID    string `json:"targetId"`
	Type  string `json:"type"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// pages lists the open pages, newest first.
func (b *Broker) pages(ctx context.Context) ([]targetInfo, error) {
	// Without the creation events the order would be the browser's own. A
	// discovery that failed also ends the wait: the pages are still listed.
	select {
	case <-b.discovered:
	case <-b.done:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	raw, err := b.call(ctx, "Target.getTargets", nil, nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		Infos []targetInfo `json:"targetInfos"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	pages := r.Infos[:0]
	for _, t := range r.Infos {
		if t.Type == "page" {
			pages = append(pages, t)
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	sort.SliceStable(pages, func(i, j int) bool { return b.created[pages[i].ID] > b.created[pages[j].ID] })
	return pages, nil
}

func (b *Broker) wsURL(kind, id string) string {
	return fmt.Sprintf("ws://127.0.0.1:%d/devtools/%s/%s", b.handle, kind, id)
}

func (b *Broker) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		pages, err := b.pages(r.Context())
		if err != nil {
			http.Error(w, "browser did not answer", http.StatusBadGateway)
			return
		}
		out := make([]map[string]string, 0, len(pages))
		for _, t := range pages {
			out = append(out, map[string]string{"id": t.ID, "type": t.Type, "title": t.Title, "url": t.URL,
				"webSocketDebuggerUrl": b.wsURL("page", t.ID)})
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/json/version", func(w http.ResponseWriter, r *http.Request) {
		raw, err := b.call(r.Context(), "Browser.getVersion", nil, nil)
		var v struct {
			Product   string `json:"product"`
			UserAgent string `json:"userAgent"`
		}
		if err != nil || json.Unmarshal(raw, &v) != nil {
			http.Error(w, "browser did not answer", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"Browser": v.Product, "User-Agent": v.UserAgent,
			"webSocketDebuggerUrl": b.wsURL("browser", b.browserID)})
	})
	mux.HandleFunc("/json/close/{id}", func(w http.ResponseWriter, r *http.Request) {
		if _, err := b.call(r.Context(), "Target.closeTarget", map[string]any{"targetId": r.PathValue("id")}, nil); err != nil {
			http.Error(w, "no such target", http.StatusNotFound)
		}
	})
	mux.HandleFunc("/devtools/page/{id}", func(w http.ResponseWriter, r *http.Request) {
		b.serveSession(w, r, "Target.attachToTarget", map[string]any{"targetId": r.PathValue("id"), "flatten": true})
	})
	mux.HandleFunc("/devtools/browser/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != b.browserID {
			http.NotFound(w, r)
			return
		}
		b.serveSession(w, r, "Target.attachToBrowserTarget", nil)
	})
	return mux
}
